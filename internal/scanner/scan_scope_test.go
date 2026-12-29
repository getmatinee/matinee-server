// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for partial scans, which touch only the changed top-level folders and widen when a change cannot stand alone

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func scopedContext(r *Scanner, library *models.Library, paths ...string) context.Context {
	cache := &scanDiscovery{dirs: map[string][]os.DirEntry{}, walks: map[string][]discoveredFile{}}
	ctx := context.WithValue(context.Background(), scanDiscoveryKey{}, cache)
	cache.scope = r.resolveScanScope(ctx, library, paths, quietLogger())
	return ctx
}

func TestScopeResolution(t *testing.T) {
	cases := []struct {
		name        string
		libraryType string
		roots       []string
		files       []string
		paths       []string
		wantFull    bool
		wantRels    []string
		wantWalked  []string
	}{
		{name: "a deeper path scans its top-level folder", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/A/sub/A.mkv", "movies/B/B.mkv"}, paths: []string{"movies/A/sub"},
			wantRels: []string{"movies/A"}, wantWalked: []string{"movies/A"}},
		{name: "a path outside the library scans nothing", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/A/A.mkv"}, paths: []string{"elsewhere/A"}},
		{name: "a deleted folder is covered but not walked", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/A/A.mkv"}, paths: []string{"movies/Gone"}, wantRels: []string{"movies/Gone"}},
		{name: "folders another server keeps are never scanned", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/A/A.mkv", "movies/@eaDir/x.mkv"}, paths: []string{"movies/@eaDir"}},
		{name: "a file in the root widens to the whole library", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/loose.mkv", "movies/A/A.mkv"}, paths: []string{"movies/loose.mkv"}, wantFull: true},
		{name: "the root itself is the whole library", libraryType: "movie", roots: []string{"movies"},
			files: []string{"movies/A/A.mkv"}, paths: []string{"movies"}, wantFull: true},
		{name: "one whole root of two keeps the other partial", libraryType: "movie", roots: []string{"movies", "more"},
			files: []string{"movies/A/A.mkv", "more/B/B.mkv"}, paths: []string{"movies", "more/B"},
			wantRels: []string{"more/B", "movies"}, wantWalked: []string{"more/B", "movies"}},
		{name: "a tv root that is one show is scanned whole", libraryType: "tv", roots: []string{"tv"},
			files: []string{"tv/Season 1/S01E01.mkv"}, paths: []string{"tv/Season 1"}, wantFull: true},
		{name: "sibling discs of one album are scanned together", libraryType: "music", roots: []string{"music"},
			files: []string{"music/Album CD1/01.flac", "music/Album CD2/01.flac", "music/Other/01.flac"}, paths: []string{"music/Album CD2"},
			wantRels: []string{"music/Album CD1", "music/Album CD2"}, wantWalked: []string{"music/Album CD1", "music/Album CD2"}},
		{name: "a disc folder in the root makes the root the album", libraryType: "music", roots: []string{"music"},
			files: []string{"music/CD1/01.flac", "music/CD2/01.flac"}, paths: []string{"music/CD2"}, wantFull: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, tc.libraryType)
			for _, p := range tc.roots {
				library.Paths = append(library.Paths, models.LibraryPath{Path: p})
			}
			for _, f := range tc.files {
				touch(t, root, f)
			}
			scope := scanScopeOf(scopedContext(r, library, tc.paths...))
			if tc.wantFull {
				if scope != nil {
					t.Fatalf("scope = %+v, want a full scan", scope)
				}
				return
			}
			if scope == nil {
				t.Fatal("got a full scan, want a partial one")
			}
			if !slices.Equal(scope.rels, tc.wantRels) {
				t.Errorf("covered = %q, want %q", scope.rels, tc.wantRels)
			}
			var walked []string
			for _, p := range library.Paths {
				for _, dir := range scope.dirs(filepath.Join(root, p.Path)) {
					walked = append(walked, r.deps.RelativeFromMediaRoot(dir))
				}
			}
			slices.Sort(walked)
			if !slices.Equal(walked, tc.wantWalked) {
				t.Errorf("walked = %q, want %q", walked, tc.wantWalked)
			}
		})
	}
}

func newScopedTVScanner(t *testing.T, roots ...string) (*Scanner, *models.Library, string) {
	t.Helper()
	stubFFprobe(t)
	return newLookupsOffScanner(t, "tv", roots...)
}

// Whole scan jobs of any library type with no provider traffic, and the caller picks the ffprobe stub
func newLookupsOffScanner(t *testing.T, libraryType string, roots ...string) (*Scanner, *models.Library, string) {
	t.Helper()
	r, library, root := newFilesystemScanner(t, libraryType)
	for _, p := range roots {
		library.Paths = append(library.Paths, models.LibraryPath{Path: p})
	}
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
	r.deps.LoadLibrary = func(uuid.UUID) (*models.Library, error) { return library, nil }
	r.deps.AssetURLFromPath = func(string, string) *string { return nil }
	r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
	return r, library, root
}

func runScan(t *testing.T, r *Scanner, library *models.Library, paths ...string) models.ScanResult {
	t.Helper()
	payload := map[string]any{"source": "changes"}
	if len(paths) > 0 {
		var raw []any
		for _, p := range paths {
			raw = append(raw, p)
		}
		payload["paths"] = raw
	}
	job := &models.LibraryJob{ID: uuid.New(), LibraryID: library.ID, JobType: "scan", Payload: payload}
	tally := &scanTally{}
	if err := r.runScanJob(context.Background(), job, tally, quietLogger(), nil); err != nil {
		t.Fatalf("scan %v: %v", paths, err)
	}
	return tally.result()
}

// Relocation pairs files by their content, so files that must stay apart cannot share it
func writeDistinct(t *testing.T, root, rel string) {
	t.Helper()
	touch(t, root, rel)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(rel), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stamped(t *testing.T, r *Scanner, path string) bool {
	t.Helper()
	return countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = $1 AND missing_since IS NOT NULL`, path) == 1
}

func indexed(t *testing.T, r *Scanner, path string) bool {
	t.Helper()
	return countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = $1`, path) == 1
}

func TestScopedTVScanStaysInsideTheChangedFolders(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	for _, show := range []string{"A", "B", "C"} {
		writeDistinct(t, root, "tv/"+show+"/Season 1/"+show+" - S01E01.mkv")
	}
	writeDistinct(t, root, "tv/B/Season 1/B - S01E02.mkv")
	runScan(t, r, library)

	writeDistinct(t, root, "tv/A/Season 1/A - S01E02.mkv")
	if err := os.RemoveAll(filepath.Join(root, "tv/C")); err != nil {
		t.Fatal(err)
	}
	writeDistinct(t, root, "tv/B/Season 1/B - S01E03.mkv")
	if err := os.Remove(filepath.Join(root, "tv/B/Season 1/B - S01E02.mkv")); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library, "tv/A", "tv/C")

	if !indexed(t, r, "tv/A/Season 1/A - S01E02.mkv") {
		t.Error("the new episode in a changed folder was not indexed")
	}
	if !stamped(t, r, "tv/C/Season 1/C - S01E01.mkv") {
		t.Error("the episode of a deleted show folder was not stamped missing")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1 AND title = 'C' AND missing_since IS NOT NULL`, library.ID); n != 1 {
		t.Error("the deleted show is not hidden")
	}
	if indexed(t, r, "tv/B/Season 1/B - S01E03.mkv") {
		t.Error("a folder outside the scope was scanned")
	}
	if stamped(t, r, "tv/B/Season 1/B - S01E02.mkv") {
		t.Error("a file outside the scope was stamped missing")
	}
}

func TestScopedScanStillHonoursAnUnavailableRoot(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv", "unmounted")
	if err := os.MkdirAll(filepath.Join(root, "unmounted"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, root, "tv/C/Season 1/C - S01E01.mkv")
	touch(t, root, "tv/D/Season 1/D - S01E01.mkv")
	runScan(t, r, library)
	if err := os.RemoveAll(filepath.Join(root, "tv/C")); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library, "tv/C")
	if stamped(t, r, "tv/C/Season 1/C - S01E01.mkv") {
		t.Error("a file was stamped missing while a root of the library is down")
	}
}

func TestScopedScanFollowsAShowRenamedBetweenFolders(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	touch(t, root, "tv/Old Name/Season 1/Show - S01E01.mkv")
	touch(t, root, "tv/Other/Season 1/Other - S01E01.mkv")
	runScan(t, r, library)
	runScan(t, r, library)
	fileID := fileIDOfPath(t, r, "tv/Old Name/Season 1/Show - S01E01.mkv")
	rename(t, root, "tv/Old Name", "tv/New Name")

	runScan(t, r, library, "tv/Old Name", "tv/New Name")
	if got := storedPath(t, r, fileID); got != "tv/New Name/Season 1/Show - S01E01.mkv" {
		t.Errorf("the file row points at %q, want the renamed folder", got)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_series WHERE root_path = 'tv/New Name'`); n != 1 {
		t.Error("the series root did not follow the rename")
	}
}

func TestScanPathsOutsideTheLibraryScanNothing(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	touch(t, root, "tv/A/Season 1/A - S01E01.mkv")
	runScan(t, r, library, "elsewhere/A")
	if indexed(t, r, "tv/A/Season 1/A - S01E01.mkv") {
		t.Error("a request for a folder outside the library scanned the library")
	}
}

func TestScopedMovieScanStacksPartsInsideTheFolder(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	r.deps.AssetURLFromPath = func(string, string) *string { return nil }
	touch(t, root, "movies/Film (2001)/Film (2001) - part1.mkv")
	touch(t, root, "movies/Film (2001)/Film (2001) - part2.mkv")
	touch(t, root, "movies/Other (2002)/Other (2002).mkv")

	if err := r.scanGenericLibrary(scopedContext(r, library, "movies/Film (2001)"), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 1 {
		t.Errorf("media rows = %d, want the two parts as one film and nothing else", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path LIKE 'movies/Film (2001)/%'`); n != 2 {
		t.Errorf("film parts indexed = %d, want 2", n)
	}
	if indexed(t, r, "movies/Other (2002)/Other (2002).mkv") {
		t.Error("a film outside the scope was indexed")
	}
}

func TestScopedMusicScanKeepsSiblingDiscsTogether(t *testing.T) {
	r, library, root := newMusicScanner(t)
	library.Paths = []models.LibraryPath{{Path: "music"}}
	touch(t, root, "music/Album CD1/01 One.flac")
	touch(t, root, "music/Album CD2/01 Two.flac")
	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	touch(t, root, "music/Album CD2/02 Three.flac")
	touch(t, root, "music/Other/01 Elsewhere.flac")

	if err := r.scanMusicLibrary(scopedContext(r, library, "music/Album CD2"), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 1 {
		t.Errorf("albums = %d, want the two discs as one album and nothing from outside the scope", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = 'music/Album CD2/02 Three.flac' AND disc_number = 2`); n != 1 {
		t.Error("the new track of disc 2 was not indexed as disc 2")
	}
	if indexed(t, r, "music/Other/01 Elsewhere.flac") {
		t.Error("an album outside the scope was indexed")
	}
}

func TestScopedRetryAsksOnlyForItemsInScope(t *testing.T) {
	r, library := localOnlyScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	inside := insertMedia(t, r, library, "Inside", "movie", "movies/Inside/Inside.mkv")
	outside := insertMedia(t, r, library, "Outside", "movie", "movies/Outside/Outside.mkv")
	ctx := scopedContext(r, library, "movies/Inside")
	if err := r.retryUnmatchedLibraryMetadata(ctx, library, quietLogger(), nil, time.Now().Add(-metadataRetryBackoff)); err != nil {
		t.Fatal(err)
	}
	if attemptStamp(t, r, inside).IsZero() {
		t.Error("the item inside the scope was not retried")
	}
	if !attemptStamp(t, r, outside).IsZero() {
		t.Error("an item outside the scope was retried")
	}
}
