// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for a file that left storage after its last scan, which answers with a code a client can show and asks for one scan

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestAVanishedFileAnswersTheCodeAndQueuesOneScan(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	f.server.jobs = scanner.New(scanner.Deps{
		DB: f.db, LogDebug: func(string, ...any) {},
		BroadcastJobByID: func(uuid.UUID) {}, NotifySchedules: func() {},
	})
	library, media, file := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'Vanishing', 'movie')`, library)
	f.exec(`INSERT INTO library_paths (id, library_id, path) VALUES ($1, $2, '/movies')`, uuid.New(), library)
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Film', 'movie')`, media, library)
	f.exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, 'movies/Film/Film.mkv')`, file, media)
	if err := os.MkdirAll(filepath.Join(root, "movies/Film"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "movies/Film/Film.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.server.openableMediaFile(context.Background(), file); err != nil {
		t.Fatalf("a file in storage was refused: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "movies/Film/Film.mkv")); err != nil {
		t.Fatal(err)
	}

	for request := range 3 {
		if _, err := f.server.openableMediaFile(context.Background(), file); !errors.Is(err, errMediaFileMissing) {
			t.Fatalf("request %d got %v, want the missing-file error", request, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	var jobs int
	for time.Now().Before(deadline) {
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM library_jobs WHERE library_id = $1 AND job_type = 'scan'`, library).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		if jobs > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if jobs != 1 {
		t.Errorf("scan jobs = %d, want one for all three requests", jobs)
	}
	var payload string
	if err := f.db.QueryRow(`SELECT payload FROM library_jobs WHERE library_id = $1`, library).Scan(&payload); err != nil || !strings.Contains(payload, `"movies/Film"`) {
		t.Errorf("payload = %s, err = %v, want the folder of the title", payload, err)
	}
	for _, tc := range []struct{ name, file, want string }{
		{"a file in a season folder", "movies/Show/Season 1/Show - S01E01.mkv", "movies/Show"},
		{"a file in the library folder itself", "movies/Heat.mkv", "movies"},
		{"a file outside of every library folder", "other/Heat/Heat.mkv", "other/Heat/Heat.mkv"},
	} {
		if got := f.server.titleFolder(library, tc.file); got != tc.want {
			t.Errorf("%s is scanned as %q, want %q", tc.name, got, tc.want)
		}
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	respondMediaFileError(c, errMediaFileMissing)
	var body map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusNotFound || body["code"] != ErrFileMissing {
		t.Errorf("answer = %d %v, want 404 with the missing-file code", recorder.Code, body)
	}
}
