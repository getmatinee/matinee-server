// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the change detection wiring, which follows the two switches and queues partial scans

package scanner

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestLibrariesDetectChangesUnlessTheirFlagSaysNo(t *testing.T) {
	for raw, want := range map[string]bool{
		``:                             true,
		`{}`:                           true,
		`{"change_detection": true}`:   true,
		`{"change_detection": false}`:  false,
		`{"change_detection": "no"}`:   true,
		`{"trickplay_enabled": false}`: true,
	} {
		if got := libraryDetectsChanges([]byte(raw)); got != want {
			t.Errorf("libraryDetectsChanges(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestWatchTargetsFollowTheSwitches(t *testing.T) {
	r, followed := newTestScanner(t, "tv")
	optedOut := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO libraries (id, name, library_type, advanced_settings) VALUES ($1, 'Opted out', 'movie', '{"change_detection": false}')
	`, optedOut); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.deps.DB.Exec(`DELETE FROM libraries WHERE id = $1`, optedOut) })
	for _, row := range []struct {
		library uuid.UUID
		path    string
	}{{followed.ID, "tv"}, {followed.ID, "more-tv"}, {optedOut, "movies"}} {
		if _, err := r.deps.DB.Exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, $2)`, row.library, row.path); err != nil {
			t.Fatal(err)
		}
	}

	roots, libraries, err := r.watchTargets(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var followedRoots []string
	for _, root := range roots {
		if root.Library == optedOut {
			t.Errorf("the opted-out library is followed at %s", root.Path)
		}
		if root.Library == followed.ID {
			followedRoots = append(followedRoots, root.Path)
		}
	}
	slices.Sort(followedRoots)
	if !slices.Equal(followedRoots, []string{"/media/more-tv", "/media/tv"}) {
		t.Errorf("followed roots = %v, want both folders of the library", followedRoots)
	}
	if off := offReason(libraries, optedOut); off != "library_off" {
		t.Errorf("the opted-out library reads %q, want library_off", off)
	}

	roots, libraries, err = r.watchTargets(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 0 {
		t.Errorf("roots with detection switched off = %v", roots)
	}
	if offReason(libraries, followed.ID) != "disabled" || offReason(libraries, optedOut) != "disabled" {
		t.Errorf("libraries with detection switched off = %+v", libraries)
	}
}

func offReason(libraries []watchedLibrary, id uuid.UUID) string {
	for _, lib := range libraries {
		if lib.id == id {
			return lib.off
		}
	}
	return "missing"
}

func TestWatchChangesQueueMediaRootRelativeUnits(t *testing.T) {
	r, library := queueScanner(t)
	r.watchChanged(library.ID, []string{"/media/tv/Show B", "/media/tv/Show A"}, time.Now())
	pending := pendingScans(t, r, library)
	if len(pending) != 1 || pending[0]["source"] != "changes" {
		t.Fatalf("pending scans = %v, want one change scan", pending)
	}
	if paths := scanPathsOf(pending[0]); !slices.Equal(paths, []string{"tv/Show A", "tv/Show B"}) {
		t.Errorf("folders = %q, want them relative to the media root", paths)
	}
	r.watchChanged(library.ID, nil, time.Now())
	pending = pendingScans(t, r, library)
	if len(pending) != 1 || len(scanPathsOf(pending[0])) != 0 {
		t.Errorf("a whole-library change left %v, want one full scan", pending)
	}
}

func TestStopClosesTheWatcher(t *testing.T) {
	r, library := newJobScanner(t, 1)
	if _, err := r.deps.DB.Exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'movies')`, library.ID); err != nil {
		t.Fatal(err)
	}
	off := false
	r.deps.CurrentScannerSettings = func() models.ScannerSettings {
		return models.ScannerSettings{AutoScan: &off, ChangeDetectionPollMinutes: 5}
	}
	r.Start()
	deadline := time.Now().Add(10 * time.Second)
	for {
		watches := r.WatchStatus()
		if len(watches) == 1 && (watches[0].Mode == "events" || watches[0].Mode == "poll") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the library was never followed: %+v", watches)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.Stop()
	if watches := r.WatchStatus(); watches != nil {
		t.Errorf("status after Stop = %+v", watches)
	}
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.watcher != nil {
		t.Error("the watcher outlived Stop")
	}
}
