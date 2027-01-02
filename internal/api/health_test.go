// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for when each admin problem is raised, when it clears, and how the banner hears about it

package api

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/diskspace"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func replaceSeam[T any](t *testing.T, seam *T, value T) {
	t.Helper()
	previous := *seam
	*seam = value
	t.Cleanup(func() { *seam = previous })
}

func problemIDs(problems []Problem) string {
	ids := make([]string, len(problems))
	for i, p := range problems {
		ids[i] = p.ID
	}
	return strings.Join(ids, ",")
}

func TestProblemReplaceKeepsTheFirstSeenTimeAndSkipsUnchangedBroadcasts(t *testing.T) {
	f := newAuthzFixture(t)
	frames := problemFeed.subscribe()
	defer problemFeed.unsubscribe(frames)
	broadcast := func() bool {
		select {
		case <-frames:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
	full := Problem{ID: "disk_space:1", Level: "error", Kind: problemKindDiskSpace, Code: "problems.diskSpaceLow", Params: map[string]string{"free_bytes": "10"}}

	f.server.replaceProblems(problemKindDiskSpace, []Problem{full})
	if !broadcast() {
		t.Fatal("a new problem was not broadcast")
	}
	since := f.server.currentProblems()[0].Since
	time.Sleep(5 * time.Millisecond)
	f.server.replaceProblems(problemKindDiskSpace, []Problem{full})
	if broadcast() {
		t.Error("an unchanged problem was broadcast again")
	}
	if got := f.server.currentProblems()[0].Since; !got.Equal(since) {
		t.Errorf("a lasting problem moved its first-seen time from %s to %s", since, got)
	}
	fuller := full
	fuller.Params = map[string]string{"free_bytes": "5"}
	f.server.replaceProblems(problemKindDiskSpace, []Problem{fuller})
	if !broadcast() {
		t.Error("a problem whose figures changed was not broadcast")
	}
	f.server.replaceProblems(problemKindDiskSpace, nil)
	if !broadcast() || len(f.server.currentProblems()) != 0 {
		t.Error("a cleared problem was not broadcast or stayed listed")
	}
}

func TestLibraryRootOffline(t *testing.T) {
	cases := []struct {
		name      string
		prepare   func(t *testing.T, root string)
		withFiles bool
		want      bool
	}{
		{"a reachable folder with content is fine", func(t *testing.T, root string) {
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "film.mkv"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}, true, false},
		{"a missing folder is offline", func(*testing.T, string) {}, true, true},
		{"a file where the folder should be is offline", func(t *testing.T, root string) {
			if err := os.WriteFile(root, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}, true, true},
		{"an empty folder under a library with files is an unmounted share", func(t *testing.T, root string) {
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
		}, true, true},
		{"an empty folder of a library not scanned yet is fine", func(t *testing.T, root string) {
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
		}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, media := newPregenFixture(t)
			library := f.seedLibrary(t, true)
			root := filepath.Join(media, "films_100%")
			f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, $2)`, library, root)
			if tc.withFiles {
				fileID := f.seedFile(t, f.seedMedia(t, library, "movie"), 1)
				f.exec(`UPDATE media_files SET file_path = $1 WHERE id = $2`, "films_100%/film.mkv", fileID)
			}
			tc.prepare(t, root)

			if first := f.server.libraryStorageProblems(t.Context()); len(first) != 0 {
				t.Fatalf("one failed check raised %s", problemIDs(first))
			}
			second := f.server.libraryStorageProblems(t.Context())
			if raised := len(second) == 1; raised != tc.want {
				t.Fatalf("raised after two checks = %t, want %t (%s)", raised, tc.want, problemIDs(second))
			}
			if !tc.want {
				return
			}
			_ = os.Remove(root)
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "film.mkv"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if again := f.server.libraryStorageProblems(t.Context()); len(again) != 0 {
				t.Errorf("storage that came back still reads offline: %s", problemIDs(again))
			}
		})
	}
}

// Stats on a dead hard mount never return, and a new one every check would pile up stuck threads
func TestAHungRootIsReportedWithoutStackingProbes(t *testing.T) {
	f, media := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, $2)`, library, filepath.Join(media, "nas"))
	replaceSeam(t, &healthProbeTimeout, 20*time.Millisecond)
	release := make(chan struct{})
	var calls atomic.Int32
	replaceSeam(t, &statPath, func(string) (os.FileInfo, error) {
		calls.Add(1)
		<-release
		return nil, fs.ErrNotExist
	})
	defer close(release)

	f.server.libraryStorageProblems(t.Context())
	problems := f.server.libraryStorageProblems(t.Context())
	if len(problems) != 1 {
		t.Errorf("a hung root raised %q after two checks, want it offline", problemIDs(problems))
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d probes started against one hung root, want 1", n)
	}
}

func TestLowDiskSpaceNeedsRoomAboveTheThresholdToClear(t *testing.T) {
	cases := []struct {
		name        string
		free, total uint64
		margin      uint64
		want        bool
	}{
		{"under the floor is low on any disk", 4 * gib, 8000 * gib, 0, true},
		{"a large healthy volume under five percent is fine", 300 * gib, 8000 * gib, 0, false},
		{"a small volume under five percent is low", 9 * gib, 200 * gib, 0, true},
		{"just above the floor is fine", 5*gib + gib/2, 100 * gib, 0, false},
		{"just above the floor still counts while the problem stands", 5*gib + gib/2, 100 * gib, lowDiskHysteresis, true},
	}
	for _, tc := range cases {
		if got := lowDiskSpace(tc.free, tc.total, tc.margin); got != tc.want {
			t.Errorf("%s: low = %t, want %t", tc.name, got, tc.want)
		}
	}

	f, _ := newPregenFixture(t)
	free := 4 * gib
	replaceSeam(t, &volumeUsage, func(string) (diskspace.Usage, error) {
		return diskspace.Usage{Volume: "data", Free: free, Total: 100 * gib}, nil
	})
	check := func() int {
		problems := f.server.diskSpaceProblems(t.Context())
		f.server.replaceProblems(problemKindDiskSpace, problems)
		return len(problems)
	}
	if check() != 1 {
		t.Fatal("4 GiB free did not raise the problem")
	}
	free = 5*gib + gib/2
	if check() != 1 {
		t.Error("half a gigabyte over the floor cleared a standing problem")
	}
	free = 7 * gib
	if check() != 0 {
		t.Error("room well above the floor did not clear the problem")
	}
}

func TestDataDirsOnOneVolumeRaiseOneProblem(t *testing.T) {
	f, _ := newPregenFixture(t)
	f.server.config.HLSCachePath = t.TempDir()
	f.server.config.BrandingPath = t.TempDir()
	replaceSeam(t, &volumeUsage, func(string) (diskspace.Usage, error) {
		return diskspace.Usage{Volume: "shared", Free: gib, Total: 100 * gib}, nil
	})
	if problems := f.server.diskSpaceProblems(t.Context()); len(problems) != 1 {
		t.Errorf("directories on one full volume raised %q, want one problem", problemIDs(problems))
	}
}

func TestALowDiskStaysReportedWhileItDoesNotAnswer(t *testing.T) {
	f, _ := newPregenFixture(t)
	f.server.config.HLSCachePath = t.TempDir()
	first := f.server.dataDirs()[0].path
	var silent bool
	free := gib
	replaceSeam(t, &volumeUsage, func(path string) (diskspace.Usage, error) {
		if silent && path == first {
			return diskspace.Usage{}, errors.New("input/output error")
		}
		if path == first {
			return diskspace.Usage{Volume: "first", Free: free, Total: 100 * gib}, nil
		}
		return diskspace.Usage{Volume: "other", Free: 50 * gib, Total: 100 * gib}, nil
	})
	check := func() int {
		problems := f.server.diskSpaceProblems(t.Context())
		f.server.replaceProblems(problemKindDiskSpace, problems)
		return len(problems)
	}
	if check() != 1 {
		t.Fatal("the full disk was not reported")
	}
	silent = true
	if check() != 1 {
		t.Error("the warning went away because the disk gave no answer")
	}
	silent, free = false, 50*gib
	if check() != 0 {
		t.Error("the warning stays although the disk answers with enough room")
	}
}

func TestUnwritableDataDirStaysUntilWritable(t *testing.T) {
	f, _ := newPregenFixture(t)
	locked := t.TempDir()
	f.server.config.BrandingPath = locked
	denied := true
	replaceSeam(t, &writableDir, func(dir string) error {
		if dir == locked && denied {
			return fs.ErrPermission
		}
		return nil
	})
	replaceSeam(t, &volumeUsage, func(string) (diskspace.Usage, error) {
		return diskspace.Usage{Volume: "data", Free: 500 * gib, Total: 1000 * gib}, nil
	})

	f.server.checkDataDirs(t.Context())
	if got := problemIDs(f.server.currentProblems()); got != "data_dir:"+locked {
		t.Fatalf("problems = %q, want the unwritable branding directory", got)
	}
	denied = false
	// The hourly write test is not due, but a standing problem is retried on every round
	f.server.runProblemChecks()
	if got := problemIDs(f.server.currentProblems()); got != "" {
		t.Errorf("a directory writable again still reads %q", got)
	}
}

func TestMailProblemFollowsTheNewestAttemptedMessage(t *testing.T) {
	type message struct {
		status   string
		attempts int
		age      time.Duration
	}
	cases := []struct {
		name     string
		enabled  bool
		messages []message
		want     bool
	}{
		{"the newest tried message failed", true, []message{{"sent", 1, 2 * time.Hour}, {"failed", 5, time.Hour}}, true},
		{"a message still retrying after a failed attempt", true, []message{{"pending", 2, time.Minute}}, true},
		{"a newer message went out", true, []message{{"failed", 5, 2 * time.Hour}, {"sent", 1, time.Hour}}, false},
		{"a retried message starts without attempts", true, []message{{"sent", 1, 2 * time.Hour}, {"pending", 0, time.Hour}}, false},
		{"mail switched off", false, []message{{"failed", 5, time.Hour}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newPregenFixture(t)
			if err := f.server.persistEmailSettings(models.EmailSettings{Enabled: tc.enabled, SMTPHost: "mail.example.test", SMTPPort: 587}); err != nil {
				t.Fatal(err)
			}
			for _, m := range tc.messages {
				f.exec(`INSERT INTO email_outbox (id, recipient, subject, body_text, body_html, status, attempts, last_error, created_at)
					VALUES ($1, 'viewer@example.test', 'Subject', 'text', 'html', $2, $3, 'connection refused', $4)`,
					uuid.New(), m.status, m.attempts, time.Now().UTC().Add(-m.age))
			}
			f.server.refreshMailProblem()
			if raised := f.server.hasProblems(problemKindEmail); raised != tc.want {
				t.Errorf("raised = %t, want %t", raised, tc.want)
			}
		})
	}
}

func TestTrickplayCapacityProblemSurvivesARestartAndClearsWithRoom(t *testing.T) {
	f, root := newPregenFixture(t)
	if err := f.server.persistJobsSettings(models.JobsSettings{TrickplayPregenEnabled: true}); err != nil {
		t.Fatal(err)
	}
	setTrickplayCap := func(server *Server, gb float64) {
		t.Helper()
		settings := defaultTranscodingSettings()
		settings.TrickplayCacheMaxGB = gb
		if err := server.persistTranscodingSettings(settings); err != nil {
			t.Fatal(err)
		}
	}
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	f.exec(`INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, $2, NOW())`, fileID, int64(1<<30))
	setTrickplayCap(f.server, 1)
	f.server.savePregenState(pregenState{LeftAtCapacity: 40})
	if !f.server.hasProblems(problemKindTrickplayCache) {
		t.Fatal("a sweep stopped at the cap with files left raised nothing")
	}

	restarted := &Server{db: f.db, config: f.server.config}
	restarted.checkTrickplayCapacity()
	if !restarted.hasProblems(problemKindTrickplayCache) {
		t.Error("the problem was forgotten across a restart")
	}
	setTrickplayCap(restarted, 100)
	restarted.checkTrickplayCapacity()
	if restarted.hasProblems(problemKindTrickplayCache) {
		t.Error("a raised cap did not clear the problem")
	}
}

func TestAlertsSocketSendsProblemsOnConnect(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.replaceProblems(problemKindEmail, []Problem{{ID: "email_delivery", Level: "warn", Kind: problemKindEmail, Code: "problems.mailDeliveryFailing"}})
	srv := httptest.NewServer(f.server.router)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/api/ws/alerts?token="+f.adminToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var frame struct {
		Type     string    `json:"type"`
		Problems []Problem `json:"problems"`
	}
	if err := conn.ReadJSON(&frame); err != nil {
		t.Fatal(err)
	}
	if frame.Type != "problems" || problemIDs(frame.Problems) != "email_delivery" {
		t.Fatalf("first frame = %+v, want the standing problems", frame)
	}

	f.server.replaceProblems(problemKindEmail, nil)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("the cleared problem never arrived: %v", err)
		}
		if err := json.Unmarshal(data, &frame); err == nil && frame.Type == "problems" {
			if len(frame.Problems) != 0 {
				t.Errorf("after clearing, problems = %s", problemIDs(frame.Problems))
			}
			return
		}
	}
}
