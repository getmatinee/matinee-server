// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for storage that does not answer, files that come back and the reasons a broken stream hands to the players

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func storedFilm(t *testing.T, f *authzFixture) (library, file uuid.UUID, path string) {
	t.Helper()
	root := t.TempDir()
	f.server.config.MediaPath = root
	f.server.jobs = scanner.New(scanner.Deps{
		DB: f.db, LogDebug: func(string, ...any) {},
		BroadcastJobByID: func(uuid.UUID) {}, NotifySchedules: func() {},
	})
	library, file = uuid.New(), uuid.New()
	media := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'Films', 'movie')`, library)
	f.exec(`INSERT INTO library_paths (id, library_id, path) VALUES ($1, $2, '/movies')`, uuid.New(), library)
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Film', 'movie')`, media, library)
	f.exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, 'movies/Film/Film.mkv')`, file, media)
	path = filepath.Join(root, "movies/Film/Film.mkv")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return library, file, path
}

func TestStorageThatDoesNotAnswerEndsTheRequest(t *testing.T) {
	f := newAuthzFixture(t)
	_, file, _ := storedFilm(t, f)
	release := make(chan struct{})
	calls := make(chan struct{}, 8)
	replaceSeam(t, &openFileTimeout, 50*time.Millisecond)
	replaceSeam(t, &checkMediaFile, func(context.Context, string) error {
		calls <- struct{}{}
		<-release
		return nil
	})
	for range 3 {
		if _, err := f.server.openableMediaFile(context.Background(), file); !errors.Is(err, errMediaStorageOffline) {
			t.Fatalf("a mount that hangs answered %v", err)
		}
	}
	<-calls
	if len(calls) != 0 {
		t.Errorf("%d more calls hang on the dead mount, want one for all requests", len(calls))
	}
	close(release)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	respondMediaFileError(c, errMediaStorageOffline)
	if code := answerCode(t, recorder); recorder.Code != http.StatusServiceUnavailable || code != ErrStorageOffline {
		t.Errorf("answer = %d %s", recorder.Code, code)
	}
}

func TestAMissingFileThatIsBackAsksForOneScan(t *testing.T) {
	f := newAuthzFixture(t)
	library, file, path := storedFilm(t, f)
	f.exec(`UPDATE media_files SET missing_since = CURRENT_TIMESTAMP WHERE id = $1`, file)
	scans := func() (n int) {
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM library_jobs WHERE library_id = $1`, library).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hidden := path + ".away"
	if err := os.Rename(path, hidden); err != nil {
		t.Fatal(err)
	}
	if _, err := f.server.openableMediaFile(context.Background(), file); !errors.Is(err, errMediaFileMissing) {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := scans(); got != 0 {
		t.Fatalf("a file that is still gone queued %d scans", got)
	}
	if err := os.Rename(hidden, path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := f.server.openableMediaFile(context.Background(), file); !errors.Is(err, errMediaFileMissing) {
			t.Fatalf("a stamped file plays before a scan looked at it: %v", err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); scans() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if got := scans(); got != 1 {
		t.Errorf("scans = %d, want one", got)
	}
}

func answerCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", recorder.Body, err)
	}
	code, _ := body["code"].(string)
	return code
}

func TestSegmentFaultsNameTheirReason(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: "/bin/true", FFprobePath: "/bin/true"})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"a damaged file", fmt.Errorf("segment 9: %w", transcode.ErrSourceDamaged), http.StatusUnprocessableEntity, ErrFileDamaged},
		{"a full disk", fmt.Errorf("segment 9: %w", transcode.ErrStorageFull), http.StatusInsufficientStorage, ErrStorageFull},
		{"an encoder still at work", transcode.ErrSegmentTimeout, http.StatusServiceUnavailable, ErrServerBusy},
		{"the end of the film", transcode.ErrSegmentPastEnd, http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			f.server.writeSegmentError(c, &transcode.Session{ID: "s", FileID: "none"}, "v0/seg-9.ts", tc.err)
			if code := answerCode(t, recorder); recorder.Code != tc.status || code != tc.code {
				t.Errorf("answer = %d %q, want %d %q", recorder.Code, code, tc.status, tc.code)
			}
		})
	}
}
