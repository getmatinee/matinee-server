// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for what the job lists and the jobs socket carry, which is everything but the log

package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Large scan logs run to megabytes, so only the single-job endpoint may send them
func TestJobListsAndFramesLeaveTheLogToTheJobEndpoint(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	jobID := uuid.New()
	f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, payload, logs) VALUES ($1, $2, 'scan', 'completed', '{}', $3)`,
		jobID, libraryID, "2026-09-15T08:00:00Z - Indexed a film\n")
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM library_jobs WHERE id = $1`, jobID) })

	f.server.jobHub = newWSHub(jobWSSendBuffer)
	frames := f.server.jobHub.subscribe()
	defer f.server.jobHub.unsubscribe(frames)
	f.server.broadcastJobByID(jobID)
	select {
	case payload := <-frames:
		var frame struct {
			Job map[string]any `json:"job"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Job["id"] != jobID.String() {
			t.Fatalf("frame carried %v, want the job", frame.Job)
		}
		if _, ok := frame.Job["logs"]; ok {
			t.Error("the job_update frame carried the log")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no frame was broadcast")
	}

	recorder := f.do(t, http.MethodGet, "/api/jobs", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("job list answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var list struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &list); err != nil || len(list.Jobs) == 0 {
		t.Fatalf("job list %s: %v", recorder.Body.String(), err)
	}
	for _, job := range list.Jobs {
		if _, ok := job["logs"]; ok {
			t.Errorf("the job list carried the log of %v", job["id"])
		}
	}

	recorder = f.do(t, http.MethodGet, "/api/libraries/"+libraryID.String()+"/jobs/"+jobID.String(), "", f.adminToken, false)
	var single map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &single); err != nil || single["logs"] != "2026-09-15T08:00:00Z - Indexed a film\n" {
		t.Errorf("the job endpoint answered %d with logs %v, want the stored log", recorder.Code, single["logs"])
	}
}

// Opening a job from the panel must not lose the library and progress the list showed for it
func TestSingleJobAnswerCarriesWhatTheListShows(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	jobID := uuid.New()
	f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, payload, progress, current_item) VALUES ($1, $2, 'scan', 'running', '{}', 40, 'Film (2020)')`,
		jobID, libraryID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM library_jobs WHERE id = $1`, jobID) })

	recorder := f.do(t, http.MethodGet, "/api/libraries/"+libraryID.String()+"/jobs/"+jobID.String(), "", f.adminToken, false)
	var single map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &single); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("job endpoint answered %d: %s", recorder.Code, recorder.Body.String())
	}
	want := map[string]any{"library_name": "authz-scratch", "progress": float64(40), "current_item": "Film (2020)", "status": "running"}
	for field, value := range want {
		if single[field] != value {
			t.Errorf("%s = %v, want %v", field, single[field], value)
		}
	}
}
