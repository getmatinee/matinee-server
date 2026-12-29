// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the scan queue, where a library keeps at most one pending scan and folder requests merge into it

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/google/uuid"
)

func TestMergeScanPayload(t *testing.T) {
	cases := []struct {
		name      string
		pending   map[string]any
		source    string
		paths     []string
		wantPaths []string
		wantSrc   string
		wantAdded bool
	}{
		{"a whole-library scan absorbs folders", map[string]any{"source": "auto"}, "changes", []string{"tv/A"}, nil, "auto", false},
		{"a whole-library request takes over a folder scan", map[string]any{"source": "changes", "paths": []any{"tv/A"}}, "user", nil, nil, "user", true},
		{"folders merge", map[string]any{"source": "changes", "paths": []any{"tv/B"}}, "changes", []string{"tv/A"}, []string{"tv/A", "tv/B"}, "changes", true},
		{"a folder already queued adds nothing", map[string]any{"source": "changes", "paths": []any{"tv/A"}}, "changes", []string{"tv/A/"}, []string{"tv/A"}, "changes", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, added := mergeScanPayload(tc.pending, tc.source, tc.paths)
			if added != tc.wantAdded {
				t.Errorf("added = %v, want %v", added, tc.wantAdded)
			}
			if paths := scanPathsOf(got); !slices.Equal(paths, tc.wantPaths) {
				t.Errorf("paths = %q, want %q", paths, tc.wantPaths)
			}
			if got["source"] != tc.wantSrc {
				t.Errorf("source = %v, want %s", got["source"], tc.wantSrc)
			}
		})
	}
}

func queueScanner(t *testing.T) (*Scanner, *models.Library) {
	t.Helper()
	r, library := newTestScanner(t, "tv")
	r.deps.BroadcastJobByID = func(uuid.UUID) {}
	r.deps.NotifySchedules = func() {}
	t.Cleanup(func() { _, _ = r.deps.DB.Exec(`DELETE FROM library_jobs WHERE library_id = $1`, library.ID) })
	return r, library
}

func seedScanJob(t *testing.T, r *Scanner, library *models.Library, status, payload string) {
	t.Helper()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO library_jobs (id, library_id, job_type, status, payload) VALUES ($1, $2, 'scan', $3, $4)
	`, uuid.New(), library.ID, status, payload); err != nil {
		t.Fatalf("seed job: %v", err)
	}
}

func pendingScans(t *testing.T, r *Scanner, library *models.Library) []map[string]any {
	t.Helper()
	rows, err := r.deps.DB.Query(`
		SELECT payload FROM library_jobs WHERE library_id = $1 AND job_type = 'scan' AND status = 'pending' ORDER BY created_at
	`, library.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		out = append(out, settingsval.JSONMap(raw))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEnqueueScan(t *testing.T) {
	type job struct{ status, payload string }
	cases := []struct {
		name      string
		existing  []job
		source    string
		paths     []string
		wantAdded bool
		wantSrc   string
		wantPaths []string
		wantNone  bool
	}{
		{name: "a folder request starts a folder scan", source: "changes", paths: []string{"tv/A"},
			wantAdded: true, wantSrc: "changes", wantPaths: []string{"tv/A"}},
		{name: "folders merge into the pending scan", existing: []job{{"pending", `{"source":"changes","paths":["tv/A"]}`}},
			source: "changes", paths: []string{"tv/B"}, wantAdded: true, wantSrc: "changes", wantPaths: []string{"tv/A", "tv/B"}},
		{name: "a pending whole-library scan absorbs folders", existing: []job{{"pending", `{"source":"auto"}`}},
			source: "changes", paths: []string{"tv/B"}, wantAdded: false, wantSrc: "auto"},
		{name: "a manual scan widens a pending folder scan", existing: []job{{"pending", `{"source":"changes","paths":["tv/A"]}`}},
			source: "user", wantAdded: true, wantSrc: "user"},
		{name: "changes during a running scan queue another one", existing: []job{{"running", `{"source":"auto"}`}},
			source: "changes", paths: []string{"tv/A"}, wantAdded: true, wantSrc: "changes", wantPaths: []string{"tv/A"}},
		{name: "a manual scan queues behind a running scan", existing: []job{{"running", `{"source":"auto"}`}},
			source: "user", wantAdded: true, wantSrc: "user"},
		{name: "a running whole-library scan satisfies the periodic scan", existing: []job{{"running", `{"source":"user"}`}},
			source: "auto", wantAdded: false, wantNone: true},
		{name: "a running folder scan does not satisfy the periodic scan", existing: []job{{"running", `{"source":"changes","paths":["tv/A"]}`}},
			source: "auto", wantAdded: true, wantSrc: "auto"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, library := queueScanner(t)
			for _, j := range tc.existing {
				seedScanJob(t, r, library, j.status, j.payload)
			}
			_, added, err := r.EnqueueScan(context.Background(), library.ID, ScanRequest{Source: tc.source, Paths: tc.paths})
			if err != nil {
				t.Fatal(err)
			}
			if added != tc.wantAdded {
				t.Errorf("added = %v, want %v", added, tc.wantAdded)
			}
			pending := pendingScans(t, r, library)
			if tc.wantNone {
				if len(pending) != 0 {
					t.Errorf("pending scans = %v, want none", pending)
				}
				return
			}
			if len(pending) != 1 {
				t.Fatalf("pending scans = %v, want exactly one", pending)
			}
			if pending[0]["source"] != tc.wantSrc {
				t.Errorf("source = %v, want %s", pending[0]["source"], tc.wantSrc)
			}
			if paths := scanPathsOf(pending[0]); !slices.Equal(paths, tc.wantPaths) {
				t.Errorf("paths = %q, want %q", paths, tc.wantPaths)
			}
		})
	}
}

// One click on scan showed two scans, since the watcher reported a folder that had changed minutes before
func TestAFullScanCoversTheChangesFromBeforeItsStart(t *testing.T) {
	started := time.Now().UTC().Truncate(time.Second)
	cases := []struct {
		name      string
		payload   string
		changedAt time.Time
		covered   bool
	}{
		{"a change from before the start", `{"source":"user"}`, started.Add(-time.Minute), true},
		{"a change since the start", `{"source":"user"}`, started.Add(time.Second), false},
		{"a change at an unknown time", `{"source":"user"}`, time.Time{}, false},
		{"a scan of other folders", `{"source":"changes","paths":["tv/Z"]}`, started.Add(-time.Minute), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, library := queueScanner(t)
			seedScanJob(t, r, library, "running", tc.payload)
			if _, err := r.deps.DB.Exec(`UPDATE library_jobs SET started_at = $2 WHERE library_id = $1`, library.ID, started); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"tv/B", "tv/A"} {
				_, added, err := r.EnqueueScan(context.Background(), library.ID, ScanRequest{Source: "changes", Paths: []string{path}, ChangedAt: tc.changedAt})
				if err != nil {
					t.Fatal(err)
				}
				if added == tc.covered {
					t.Errorf("%s: added = %v with covered = %v", path, added, tc.covered)
				}
			}
			if pending := pendingScans(t, r, library); (len(pending) == 0) != tc.covered {
				t.Fatalf("pending scans = %v with covered = %v", pending, tc.covered)
			}
			if !tc.covered {
				return
			}
			r.resetStaleRunningJobs()
			pending := pendingScans(t, r, library)
			if len(pending) != 1 || !slices.Equal(scanPathsOf(pending[0]), []string{"tv/A", "tv/B"}) {
				t.Errorf("after an interrupted scan the queue holds %v, want the folders it covered", pending)
			}
		})
	}
}

func TestEnqueueScanOfAnUnknownLibraryIsNotFound(t *testing.T) {
	r, _ := queueScanner(t)
	if _, _, err := r.EnqueueScan(context.Background(), uuid.New(), ScanRequest{Source: "user"}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("err = %v, want sql.ErrNoRows", err)
	}
}

func TestConcurrentEnqueuesLeaveOnePendingScan(t *testing.T) {
	r, library := queueScanner(t)
	const requests = 16
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for i := range requests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := r.EnqueueScan(context.Background(), library.ID, ScanRequest{Source: "changes", Paths: []string{fmt.Sprintf("tv/Show %02d", i)}}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	pending := pendingScans(t, r, library)
	if len(pending) != 1 {
		t.Fatalf("pending scans = %d, want one", len(pending))
	}
	if paths := scanPathsOf(pending[0]); len(paths) != requests {
		t.Errorf("the pending scan holds %d folders, want %d", len(paths), requests)
	}
}

// No event reports the folders of an interrupted change scan a second time, so the boot reset queues them again
func TestInterruptedFolderScanIsQueuedAgainAtBoot(t *testing.T) {
	r, library := queueScanner(t)
	seedScanJob(t, r, library, "running", `{"source":"changes","paths":["tv/A","tv/B"]}`)
	seedScanJob(t, r, library, "running", `{"source":"auto"}`)
	r.resetStaleRunningJobs()
	if n := countRows(t, r, `SELECT COUNT(*) FROM library_jobs WHERE library_id = $1 AND status = 'failed'`, library.ID); n != 2 {
		t.Errorf("failed jobs = %d, want both interrupted scans", n)
	}
	pending := pendingScans(t, r, library)
	if len(pending) != 1 {
		t.Fatalf("pending scans = %v, want one", pending)
	}
	if paths := scanPathsOf(pending[0]); !slices.Equal(paths, []string{"tv/A", "tv/B"}) {
		t.Errorf("queued folders = %q, want the interrupted ones", paths)
	}
}

// Fresh installs scan each library they add, so the first automatic scan waits one interval instead of repeating that
func TestAutoScanWaitsOneIntervalAfterFirstStart(t *testing.T) {
	r, library := queueScanner(t)
	r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{AutoScanIntervalHours: 24} }
	var stamped []string
	activated := time.Time{}
	r.deps.JobActivatedAt = func(string) (time.Time, bool) { return activated, !activated.IsZero() }
	r.deps.MarkJobActivated = func(id string) {
		stamped = append(stamped, id)
		activated = time.Now()
	}
	for pass := 1; pass <= 2; pass++ {
		if err := r.enqueueAutomaticScansIfDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(pendingScans(t, r, library)) != 0 {
		t.Error("the first automatic pass queued a scan right after setup")
	}
	if !slices.Equal(stamped, []string{"auto_scan"}) {
		t.Errorf("stamps = %q, want one auto_scan stamp", stamped)
	}
	activated = time.Now().Add(-25 * time.Hour)
	if err := r.enqueueAutomaticScansIfDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(pendingScans(t, r, library)) != 1 {
		t.Error("the automatic scan did not run once its interval had passed")
	}
}
