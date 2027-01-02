// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the stored folders of a library

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

func TestLibraryListsAndFoldersAreArraysWhenEmpty(t *testing.T) {
	f := newAuthzFixture(t)
	list := func(token string) []models.Library {
		t.Helper()
		rec := f.do(t, http.MethodGet, "/api/libraries", "", token, false)
		var libraries []models.Library
		if err := json.Unmarshal(rec.Body.Bytes(), &libraries); err != nil || rec.Code != http.StatusOK || libraries == nil {
			t.Fatalf("expected a library array, got %d %s", rec.Code, rec.Body)
		}
		return libraries
	}
	if got := list(f.adminToken); len(got) != 0 {
		t.Fatalf("fresh server returned %v", got)
	}
	f.seedLibrary(t, false)
	if got := list(f.viewerToken); len(got) != 0 {
		t.Fatalf("user without access received %v", got)
	}
	if got := list(f.adminToken); len(got) != 1 || got[0].Paths == nil || len(got[0].Paths) != 0 {
		t.Fatalf("expected one library with an empty folder array, got %v", got)
	}
}

// The folders come back in the order the admin entered them, which is also the order the scanner walks them
func TestLibraryFoldersKeepTheirOrder(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	want := []string{"/media/movies-a", "/media/movies-b", "/media/movies-c"}
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := replaceLibraryPaths(tx, library, want); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	loaded, err := f.server.loadLibrary(library)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range loaded.Paths {
		got = append(got, p.Path)
	}
	if !slices.Equal(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
}

func TestOneFolderSpelledTwiceIsStoredOnce(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	deps := f.server.scannerDeps()
	deps.BroadcastJobByID = func(uuid.UUID) {}
	f.server.jobs = scanner.New(deps)
	for _, folder := range []string{"movies", "shows"} {
		if err := os.Mkdir(filepath.Join(root, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	send := func(method, url string, paths ...string) models.Library {
		t.Helper()
		body, err := json.Marshal(LibraryRequest{Name: "Films", LibraryType: "movie", Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		rec := f.do(t, method, url, string(body), f.adminToken, false)
		if rec.Code >= http.StatusBadRequest {
			t.Fatalf("%s answered %d: %s", method, rec.Code, rec.Body)
		}
		var library models.Library
		if err := json.Unmarshal(rec.Body.Bytes(), &library); err != nil {
			t.Fatal(err)
		}
		return library
	}
	stored := func(library models.Library) []string {
		var paths []string
		for _, p := range library.Paths {
			paths = append(paths, p.Path)
		}
		return paths
	}
	created := send(http.MethodPost, "/api/libraries", "/movies", "/movies", "movies/", filepath.Join(root, "movies"), " ")
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, created.ID) })
	if got := stored(created); !slices.Equal(got, []string{"/movies"}) {
		t.Fatalf("created with %v, want the folder once", got)
	}
	updated := send(http.MethodPatch, "/api/libraries/"+created.ID.String(), "/movies", "/shows", "/shows/")
	if got := stored(updated); !slices.Equal(got, []string{"/movies", "/shows"}) {
		t.Errorf("updated to %v, want each folder once", got)
	}
	if f.server.pathRemoved(updated.Paths, []string{"movies/", "shows"}) || !f.server.samePathSet(updated.Paths, []string{"shows", "movies/"}) {
		t.Error("another spelling of the same folders reads as a change, which cancels jobs and scans again")
	}
}

// Folder names tell how the server is set up, which is nobody's business but the administrator's
func TestOrdinaryAccountsGetNoServerPaths(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'tv', scanner = 'secret-scanner', advanced_settings = $2, metadata_settings = $3, created_by = $4 WHERE id = $1`, library,
		`{"show_recently_added":false,"trickplay":true}`, `{"lookups_enabled":false}`, f.admin)
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, '/secret-root')`, library)
	film := f.seedMedia(t, library, "movie")
	f.exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'secret-root/Film/Film.mkv')`, film)
	series := f.seedMedia(t, library, "tv_series")
	show, season, file := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO tv_series (id, media_id, root_path) VALUES ($1, $2, 'secret-root/Show')`, show, series)
	f.exec(`INSERT INTO tv_seasons (id, series_id, season_number, folder_path) VALUES ($1, $2, 1, 'secret-root/Show/Season 1')`, season, show)
	f.exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, 'secret-root/Show/Season 1/Pilot.mkv')`, file, series)
	f.exec(`INSERT INTO tv_episodes (season_id, episode_number, title, file_path, media_file_id) VALUES ($1, 1, 'Pilot', 'secret-root/Show/Season 1/Pilot.mkv', $2)`, season, file)

	for url, name := range map[string]string{
		"/api/libraries":                                     "show_recently_added",
		"/api/libraries/" + library.String():                 "show_recently_added",
		"/api/media/" + film.String():                        "Film.mkv",
		"/api/tv/" + series.String():                         "Pilot.mkv",
		"/api/tv/" + series.String() + "/seasons":            "season_number",
		"/api/tv/" + series.String() + "/seasons/1/episodes": "Pilot.mkv",
	} {
		viewer := f.do(t, http.MethodGet, url, "", f.viewerToken, false)
		if viewer.Code != http.StatusOK || !strings.Contains(viewer.Body.String(), name) {
			t.Errorf("%s answered %d without %s: %s", url, viewer.Code, name, viewer.Body)
		}
		for _, secret := range []string{"secret", "lookups_enabled", "trickplay", f.admin.String()} {
			if strings.Contains(viewer.Body.String(), secret) {
				t.Errorf("%s tells an ordinary account %q: %s", url, secret, viewer.Body)
			}
		}
		if admin := f.do(t, http.MethodGet, url, "", f.adminToken, false); !strings.Contains(admin.Body.String(), "secret-root") {
			t.Errorf("%s hides the folders from the administrator: %s", url, admin.Body)
		}
	}
}
