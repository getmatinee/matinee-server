// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the last scan and the files with problems that the library list names

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

func TestLibraryListNamesTheLastScanThatEndedToAdminsOnly(t *testing.T) {
	f := newAuthzFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	job := func(library uuid.UUID, kind, status string, result any, completed any) {
		f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, payload, result, completed_at) VALUES ($1, $2, $3, $4, '{}', $5, $6)`,
			uuid.New(), library, kind, status, result, completed)
	}
	scanned, broken, busy, fresh := f.seedLibrary(t, true), f.seedLibrary(t, true), f.seedLibrary(t, true), f.seedLibrary(t, true)
	job(scanned, "scan", "completed", `{"added":2,"replaced":0,"removed":1,"failed":0,"problems":{"unreadable":7,"duplicates":9}}`, now.Add(-time.Hour))
	job(scanned, "scan", "completed", `{"added":9,"replaced":0,"removed":0,"failed":0}`, now.Add(-2*time.Hour))
	job(scanned, "metadata_refresh", "completed", nil, now)
	job(broken, "scan", "completed", `{"problems":{"unreadable":3}}`, now.Add(-2*time.Hour))
	job(broken, "scan", "failed", `{"added":4,"problems":{"unreadable":0}}`, now.Add(-time.Hour))
	job(busy, "scan", "completed", nil, now.Add(-time.Hour))
	job(busy, "scan", "running", nil, nil)
	job(busy, "scan", "cancelled", nil, now)

	problems := map[uuid.UUID]*models.FileProblemCounts{}
	list := func(token string, kids bool) map[uuid.UUID]*models.LastScan {
		t.Helper()
		rec := f.do(t, http.MethodGet, "/api/libraries", "", token, kids)
		var libraries []models.Library
		if err := json.Unmarshal(rec.Body.Bytes(), &libraries); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("expected a library array, got %d %s", rec.Code, rec.Body)
		}
		scans := map[uuid.UUID]*models.LastScan{}
		for _, library := range libraries {
			scans[library.ID] = library.LastScan
			problems[library.ID] = library.FileProblems
		}
		return scans
	}

	scans := list(f.adminToken, false)
	if got := scans[scanned]; got == nil || got.Status != "completed" || !got.FinishedAt.Equal(now.Add(-time.Hour)) || got.Result == nil || got.Result.Added != 2 || got.Result.Removed != 1 {
		t.Errorf("the newest scan of the library = %+v", got)
	}
	if got := scans[broken]; got == nil || got.Status != "failed" || got.Result == nil || got.Result.Added != 4 {
		t.Errorf("a failed scan after a good one = %+v, want the failed one", got)
	}
	if got := problems[scanned]; got == nil || *got != (models.FileProblemCounts{Unreadable: 7, Duplicates: 9}) {
		t.Errorf("files with problems = %+v, want those of the newest scan", got)
	}
	if got := problems[broken]; got == nil || got.Unreadable != 3 {
		t.Errorf("after a failed scan the files with problems = %+v, want those of the last scan that got to the end", got)
	}
	if got := scans[busy]; got == nil || got.Status != "completed" || !got.FinishedAt.Equal(now.Add(-time.Hour)) {
		t.Errorf("while a scan runs and after a cancelled one = %+v, want the last one that ended by itself", got)
	}
	if got := scans[fresh]; got != nil {
		t.Errorf("a library that was never scanned = %+v", got)
	}
	for id, scan := range list(f.viewerToken, false) {
		if scan != nil || problems[id] != nil {
			t.Errorf("a viewer sees the scan of library %s: %+v, %+v", id, scan, problems[id])
		}
	}
	for id, scan := range list(f.adminToken, true) {
		if scan != nil {
			t.Errorf("kids mode sees the scan of library %s: %+v", id, scan)
		}
	}
}

func TestOnlyAnAdministratorOutsideKidsModeReadsTheFilesWithProblems(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.jobs = scanner.New(scanner.Deps{DB: f.db})
	library := f.seedLibrary(t, true)
	media := f.seedMedia(t, library, "movie")
	file := f.seedFile(t, media, 1)
	f.exec(`UPDATE media_files SET file_path = 'movies/Heat.mkv', file_size = 5, mtime = 7 WHERE id = $1`, file)
	f.exec(`INSERT INTO media_file_probes (media_file_id, file_size, mtime, unreadable) VALUES ($1, 5, 7, TRUE)`, file)
	path := "/api/libraries/" + library.String() + "/file-problems"
	for _, tc := range []struct {
		who, token string
		kids       bool
		want       int
	}{
		{"an administrator", f.adminToken, false, http.StatusOK},
		{"an administrator in kids mode", f.adminToken, true, http.StatusForbidden},
		{"a viewer", f.viewerToken, false, http.StatusForbidden},
	} {
		rec := f.do(t, http.MethodGet, path, "", tc.token, tc.kids)
		if rec.Code != tc.want {
			t.Errorf("%s gets %d %s, want %d", tc.who, rec.Code, rec.Body, tc.want)
		}
		if tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), `{"kind":"unreadable","path":"movies/Heat.mkv"}`) {
			t.Errorf("%s reads %s", tc.who, rec.Body)
		}
	}
}
