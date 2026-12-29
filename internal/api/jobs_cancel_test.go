// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the guards on the job cancel route and for the jobs a library change stops

package api

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

func TestCancelJobIsAdminOnlyAndAnswers404ForAJobThatIsNotRunning(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	pendingID := uuid.New()
	f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, payload) VALUES ($1, $2, 'scan', 'pending', '{}')`,
		pendingID, libraryID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM library_jobs WHERE id = $1`, pendingID) })
	path := "/api/libraries/" + libraryID.String() + "/jobs/"

	refusals := []struct {
		who   string
		token string
		kids  bool
	}{
		{"a plain user", f.viewerToken, false},
		{"an admin whose device is in kids mode", f.adminToken, true},
	}
	for _, refusal := range refusals {
		recorder := f.do(t, http.MethodDelete, path+pendingID.String(), "", refusal.token, refusal.kids)
		if recorder.Code != http.StatusForbidden {
			t.Errorf("%s answered %d, want %d: %s", refusal.who, recorder.Code, http.StatusForbidden, recorder.Body.String())
		}
	}

	cases := []struct {
		name  string
		jobID string
	}{
		{"an unknown job", uuid.NewString()},
		{"a job that is still pending", pendingID.String()},
	}
	for _, tc := range cases {
		recorder := f.do(t, http.MethodDelete, path+tc.jobID, "", f.adminToken, false)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("cancelling %s answered %d, want %d: %s", tc.name, recorder.Code, http.StatusNotFound, recorder.Body.String())
		}
	}
	var status string
	if err := f.db.QueryRow(`SELECT status FROM library_jobs WHERE id = $1`, pendingID).Scan(&status); err != nil || status != "pending" {
		t.Errorf("the pending job is now %q, %v, want it left alone", status, err)
	}
}

// Running scans loaded their library once, so deleting it or dropping a folder has to stop them
func TestLibraryChangesCancelTheirRunningScan(t *testing.T) {
	cases := []struct {
		name   string
		change func(f *authzFixture, libraryID uuid.UUID) (string, string, string)
	}{
		{"deleting the library", func(f *authzFixture, libraryID uuid.UUID) (string, string, string) {
			return http.MethodDelete, "/api/libraries/" + libraryID.String(), ""
		}},
		{"removing one of its folders", func(f *authzFixture, libraryID uuid.UUID) (string, string, string) {
			return http.MethodPatch, "/api/libraries/" + libraryID.String(), `{"name":"authz-scratch","paths":["Kept"]}`
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			libraryID := f.seedLibrary(t, true)
			f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'Kept'), ($1, 'Dropped')`, libraryID)
			entered, release := make(chan struct{}), make(chan struct{})
			finished := make(chan string, 1)
			var once sync.Once
			off := false
			r := scanner.New(scanner.Deps{
				DB: f.db, Config: &config.Config{JobWorkers: 1},
				LogDebug: t.Logf, DebugEnabled: func() bool { return false },
				BroadcastJobByID: func(uuid.UUID) {}, NotifySchedules: func() {},
				CurrentScannerSettings: func() models.ScannerSettings {
					return models.ScannerSettings{AutoScan: &off, ChangeDetection: &off}
				},
				LoadLibrary: func(id uuid.UUID) (*models.Library, error) {
					once.Do(func() {
						close(entered)
						<-release
					})
					return &models.Library{ID: id}, nil
				},
				Emit: func(event string, payload map[string]any) {
					if event != "job.completed" {
						return
					}
					select {
					case finished <- payload["status"].(string):
					default:
					}
				},
			})
			f.server.jobs = r
			f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, payload) VALUES ($1, $2, 'scan', 'pending', '{}')`, uuid.New(), libraryID)
			r.Start()
			t.Cleanup(func() { r.Stop() })
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the scan never started")
			}

			method, path, body := tc.change(f, libraryID)
			recorder := f.do(t, method, path, body, f.adminToken, false)
			close(release)
			if recorder.Code != http.StatusOK {
				t.Fatalf("change answered %d: %s", recorder.Code, recorder.Body.String())
			}
			select {
			case status := <-finished:
				if status != "cancelled" {
					t.Errorf("the scan ended %q, want cancelled", status)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the scan never finished")
			}
		})
	}
}
