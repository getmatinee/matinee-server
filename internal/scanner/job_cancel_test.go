// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for cancelling a running job, from an administrator and from the scanner's own shutdown

package scanner

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Movie library of count one-file folders, with every dependency a whole job needs
func newJobScanner(t *testing.T, count int) (*Scanner, *models.Library) {
	t.Helper()
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	for i := range count {
		touch(t, root, fmt.Sprintf("movies/Film %04d/Film %04d.mkv", i, i))
	}
	r.deps.Config = &config.Config{MediaPath: root, JobWorkers: 1}
	r.deps.LoadLibrary = func(uuid.UUID) (*models.Library, error) { return library, nil }
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	r.deps.BroadcastJobByID = func(uuid.UUID) {}
	r.deps.NotifySchedules = func() {}
	r.deps.DebugEnabled = func() bool { return false }
	off := false
	r.deps.CurrentScannerSettings = func() models.ScannerSettings {
		return models.ScannerSettings{AutoScan: &off, ChangeDetection: &off}
	}
	return r, library
}

func insertScanJob(t *testing.T, r *Scanner, library *models.Library, status string) *models.LibraryJob {
	t.Helper()
	job := &models.LibraryJob{ID: uuid.New(), LibraryID: library.ID, JobType: "scan", Payload: map[string]any{}}
	if _, err := r.deps.DB.Exec(`
		INSERT INTO library_jobs (id, library_id, job_type, status, payload) VALUES ($1, $2, 'scan', $3, '{}')
	`, job.ID, library.ID, status); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	t.Cleanup(func() { _, _ = r.deps.DB.Exec(`DELETE FROM library_jobs WHERE id = $1`, job.ID) })
	return job
}

func jobState(t *testing.T, r *Scanner, jobID uuid.UUID) (string, string) {
	t.Helper()
	var status, logs string
	if err := r.deps.DB.QueryRow(`SELECT status, COALESCE(logs, '') FROM library_jobs WHERE id = $1`, jobID).Scan(&status, &logs); err != nil {
		t.Fatalf("read job: %v", err)
	}
	return status, logs
}

// The scan checks before every file, so only the file in flight when the request lands may still be indexed
func TestCancelledScanStopsAtTheNextFileAndEndsCancelled(t *testing.T) {
	const files = 300
	r, library := newJobScanner(t, files)
	job := insertScanJob(t, r, library, "running")

	relative := r.deps.RelativeFromMediaRoot
	var calls, atCancel int64
	var once sync.Once
	r.deps.RelativeFromMediaRoot = func(path string) string {
		if atomic.AddInt64(&calls, 1) == 20 {
			once.Do(func() {
				if !r.CancelJob(job.ID) {
					t.Error("CancelJob found no running job under the id")
				}
				atomic.StoreInt64(&atCancel, int64(countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID)))
			})
		}
		return relative(path)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.processJob(job)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the cancelled job did not return within 20s")
	}

	status, logs := jobState(t, r, job.ID)
	if status != "cancelled" {
		t.Fatalf("job status = %q, want cancelled", status)
	}
	if !strings.Contains(logs, "Job cancelled: cancelled by an administrator") {
		t.Errorf("job log carries no cancellation line:\n%s", logs)
	}
	indexed := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID)
	snapshot := int(atomic.LoadInt64(&atCancel))
	if indexed > snapshot+1 {
		t.Errorf("%d items indexed, %d at the cancel request, want at most the one in flight", indexed, snapshot)
	}
	if indexed >= files/2 {
		t.Errorf("%d of %d files were indexed, the scan did not stop", indexed, files)
	}
	time.Sleep(200 * time.Millisecond)
	if again := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); again != indexed {
		t.Errorf("%d items after the job returned, was %d, something kept indexing", again, indexed)
	}
	if r.CancelJob(job.ID) {
		t.Error("a finished job still counts as running")
	}
}

func TestACancelledScanQueuesTheFoldersItCovered(t *testing.T) {
	for _, cancelled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelled %v", cancelled), func(t *testing.T) {
			r, library := newJobScanner(t, 30)
			job := insertScanJob(t, r, library, "running")
			if _, err := r.deps.DB.Exec(`UPDATE library_jobs SET started_at = NOW() WHERE id = $1`, job.ID); err != nil {
				t.Fatal(err)
			}
			relative := r.deps.RelativeFromMediaRoot
			var once sync.Once
			r.deps.RelativeFromMediaRoot = func(path string) string {
				once.Do(func() {
					request := ScanRequest{Source: "changes", Paths: []string{"movies/Film 0001"}, ChangedAt: time.Now().Add(-time.Hour)}
					if _, added, err := r.EnqueueScan(t.Context(), library.ID, request); err != nil || added {
						t.Errorf("the running scan did not cover the folder: added = %v, err = %v", added, err)
					}
					if cancelled {
						r.CancelJob(job.ID)
					}
				})
				return relative(path)
			}
			r.processJob(job)
			pending := pendingScans(t, r, library)
			if !cancelled {
				if len(pending) != 0 {
					t.Errorf("a completed scan left %v in the queue", pending)
				}
				return
			}
			if len(pending) != 1 || !slices.Equal(scanPathsOf(pending[0]), []string{"movies/Film 0001"}) {
				t.Errorf("the queue holds %v, want the folder the cancelled scan covered", pending)
			}
		})
	}
}

func TestStopReturnsPromptlyWithNoRunningJob(t *testing.T) {
	r, _ := newJobScanner(t, 0)
	r.Start()
	started := time.Now()
	if !r.Stop() {
		t.Fatal("scanner workers did not drain")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Stop took %s with idle workers", elapsed)
	}
	r.Stop()
}

// Otherwise the next boot reports the job as interrupted and starts it over
func TestStopCancelsARunningJob(t *testing.T) {
	r, library := newJobScanner(t, 600)
	relative := r.deps.RelativeFromMediaRoot
	r.deps.RelativeFromMediaRoot = func(path string) string {
		time.Sleep(2 * time.Millisecond)
		return relative(path)
	}
	job := insertScanJob(t, r, library, "pending")
	r.Start()

	deadline := time.Now().Add(15 * time.Second)
	for {
		status, _ := jobState(t, r, job.ID)
		indexed := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID)
		if status == "running" && indexed >= 3 {
			break
		}
		if status != "pending" && status != "running" {
			t.Fatalf("job reached %q before Stop was called", status)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job did not start indexing within 15s, status %q, %d items", status, indexed)
		}
		time.Sleep(10 * time.Millisecond)
	}

	started := time.Now()
	r.Stop()
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("Stop took %s, want the job to stop at its next file", elapsed)
	}
	status, logs := jobState(t, r, job.ID)
	if status != "cancelled" {
		t.Fatalf("job status after Stop = %q, want cancelled", status)
	}
	if !strings.Contains(logs, "server is shutting down") {
		t.Errorf("job log does not name the shutdown as the cause:\n%s", logs)
	}
	r.resetStaleRunningJobs()
	if status, _ := jobState(t, r, job.ID); status != "cancelled" {
		t.Errorf("the boot reset turned the cancelled job into %q", status)
	}
}

// The stored library counts follow every job, since a failed or cancelled one can still have changed rows
func TestEveryFinishedJobReportsItsLibraryChanged(t *testing.T) {
	for _, tc := range []struct {
		jobType, status string
	}{{"scan", "completed"}, {"no_such_job", "failed"}} {
		t.Run(tc.status, func(t *testing.T) {
			r, library := newJobScanner(t, 2)
			var changed []uuid.UUID
			r.deps.LibraryChanged = func(id uuid.UUID) { changed = append(changed, id) }
			job := insertScanJob(t, r, library, "running")
			job.JobType = tc.jobType
			r.processJob(job)
			if status, logs := jobState(t, r, job.ID); status != tc.status {
				t.Fatalf("job status = %q, want %q\n%s", status, tc.status, logs)
			}
			if len(changed) != 1 || changed[0] != library.ID {
				t.Errorf("libraries reported changed = %v, want only %s", changed, library.ID)
			}
		})
	}
}
