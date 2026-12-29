// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for removing vanished files, where each media shape loses its rows differently and an unreachable root loses nothing

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Media root is a temp dir, so files can really vanish
func newFilesystemScanner(t *testing.T, libraryType string) (*Scanner, *models.Library, string) {
	t.Helper()
	r, library := newTestScanner(t, libraryType)
	root := t.TempDir()
	r.deps.Config = &config.Config{MediaPath: root}
	r.deps.RelativeFromMediaRoot = func(path string) string {
		return strings.TrimPrefix(strings.TrimPrefix(path, root), "/")
	}
	r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{} }
	r.deps.AlertCoded = func(string, string, string, map[string]string) {}
	return r, library, root
}

// Keeps a missing file for one day, which the stamps markGoneLongAgo backdates are past
func allowRemoval(r *Scanner) {
	r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{MissingRetentionDays: 1} }
}

// Backdates the missing stamp of the named files, or of all when none is named, past any retention period
func markGoneLongAgo(t *testing.T, r *Scanner, paths ...string) {
	t.Helper()
	long := time.Now().Add(-400 * 24 * time.Hour)
	if len(paths) == 0 {
		if _, err := r.deps.DB.Exec(`UPDATE media_files SET missing_since = $1 WHERE missing_since IS NOT NULL`, long); err != nil {
			t.Fatalf("backdate the missing stamps: %v", err)
		}
		return
	}
	for _, path := range paths {
		if _, err := r.deps.DB.Exec(`UPDATE media_files SET missing_since = $1 WHERE file_path = $2`, long, path); err != nil {
			t.Fatalf("backdate %s: %v", path, err)
		}
	}
}

// The two scans a removal takes. One stamps what storage does not hold, the next removes what stayed away
func cleanupUntilRemoved(t *testing.T, r *Scanner, library *models.Library, logf jobLogger) error {
	t.Helper()
	if err := r.cleanupMissingFiles(context.Background(), library, logf); err != nil {
		return err
	}
	markGoneLongAgo(t, r)
	return r.cleanupMissingFiles(context.Background(), library, logf)
}

func touch(t *testing.T, root, rel string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
		t.Fatalf("touch %s: %v", rel, err)
	}
}

func countRows(t *testing.T, r *Scanner, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.deps.DB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestDefaultCleanupKeepsMissingStorageAndHistory(t *testing.T) {
	for _, path := range []string{"storage/Film.mkv", "storage/nested/Film.mkv"} {
		t.Run(path, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{} }
			library.Paths = []models.LibraryPath{{Path: "storage"}}
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "nested") {
				touch(t, root, "storage/available.mkv")
				insertMedia(t, r, library, "Available", "movie", "storage/available.mkv")
			}
			id := insertMedia(t, r, library, "Missing", "movie", path)
			file := r.loadKnownFiles(library.ID)[path]
			seedMediaAssociations(t, r, id, file.id)
			for range 2 {
				if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(string, string) {})); err != nil {
					t.Fatal(err)
				}
				for _, table := range []string{"media_files", "play_events", "user_list_items"} {
					if n := countRows(t, r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, id); n != 1 {
						t.Fatalf("%s lost missing storage state", table)
					}
				}
			}
			touch(t, root, path)
			if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(string, string) {})); err != nil {
				t.Fatal(err)
			}
			if restored := r.loadKnownFiles(library.ID)[path]; restored.id != file.id {
				t.Fatal("returning storage changed the file identity")
			}
		})
	}
}

func TestCleanupMissingFilesPerShape(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/.keep")

	// Stacked films keep their row while one part remains
	touch(t, root, "movies/Two Parter/part1.mkv")
	film := insertMedia(t, r, library, "Two Parter", "movie",
		"movies/Two Parter/part1.mkv", "movies/Two Parter/part2.mkv")
	// Films whose only file is gone go with it
	gone := insertMedia(t, r, library, "Gone", "movie", "movies/Gone/gone.mkv")
	// Files the index rules reject, such as a sample, are dropped even though they exist
	touch(t, root, "movies/Kept/Kept.mkv")
	touch(t, root, "movies/Kept/sample.mkv")
	kept := insertMedia(t, r, library, "Kept", "movie", "movies/Kept/Kept.mkv", "movies/Kept/sample.mkv")

	quiet := jobLogger(func(string, string) {})
	if err := cleanupUntilRemoved(t, r, library, quiet); err != nil {
		t.Fatal(err)
	}

	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1`, film); n != 1 {
		t.Errorf("stacked film keeps %d files, want the remaining part only", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 1 {
		t.Error("a stacked film with one part left must survive")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, gone); n != 0 {
		t.Error("a film without any file left must be removed")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1`, kept); n != 1 {
		t.Errorf("the sample must be dropped and the feature kept, got %d files", n)
	}
}

func TestCleanupMissingFilesSeriesLosesTheEpisodeOnly(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	touch(t, root, "tv/Show/Season 1/Show - S01E01.mkv")
	series := insertMedia(t, r, library, "Show", "tv_series",
		"tv/Show/Season 1/Show - S01E01.mkv", "tv/Show/Season 1/Show - S01E02.mkv")

	if err := cleanupUntilRemoved(t, r, library, jobLogger(func(string, string) {})); err != nil {
		t.Fatal(err)
	}

	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1`, series); n != 1 {
		t.Errorf("series keeps %d files, want 1", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, series); n != 1 {
		t.Error("a series with a file left must survive the cleanup")
	}
}

func seedSeason(t *testing.T, r *Scanner, seriesID uuid.UUID, number int, paths ...string) uuid.UUID {
	t.Helper()
	seasonID := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO tv_seasons (id, series_id, season_number, episode_count) VALUES ($1, $2, $3, $4)
	`, seasonID, seriesID, number, len(paths)); err != nil {
		t.Fatalf("insert season: %v", err)
	}
	for i, path := range paths {
		var fileID uuid.UUID
		if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE file_path = $1`, path).Scan(&fileID); err != nil {
			t.Fatalf("file %s: %v", path, err)
		}
		if _, err := r.deps.DB.Exec(`
			INSERT INTO tv_episodes (season_id, episode_number, file_path, media_file_id) VALUES ($1, $2, $3, $4)
		`, seasonID, i+1, path, fileID); err != nil {
			t.Fatalf("insert episode: %v", err)
		}
	}
	return seasonID
}

// Shows with an episode left stay and are recounted
func TestCleanupMissingFilesPrunesEmptySeasonsAndSeries(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	touch(t, root, "tv/Show/Season 1/Show - S01E01.mkv")
	series, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	for _, path := range []string{"tv/Show/Season 1/Show - S01E01.mkv", "tv/Show/Season 2/Show - S02E01.mkv", "tv/Show/Season 2/Show - S02E02.mkv"} {
		if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, series, path); err != nil {
			t.Fatalf("insert file: %v", err)
		}
	}
	seedSeason(t, r, seriesID, 1, "tv/Show/Season 1/Show - S01E01.mkv")
	seedSeason(t, r, seriesID, 2, "tv/Show/Season 2/Show - S02E01.mkv", "tv/Show/Season 2/Show - S02E02.mkv")
	quiet := jobLogger(func(string, string) {})

	if err := cleanupUntilRemoved(t, r, library, quiet); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_seasons WHERE series_id = $1`, seriesID); n != 1 {
		t.Errorf("%d seasons left, want only the one with a file", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, series); n != 1 {
		t.Fatal("a show with an episode left was removed")
	}
	var seasons, episodes int
	if err := r.deps.DB.QueryRow(`SELECT total_seasons, total_episodes FROM tv_series WHERE id = $1`, seriesID).Scan(&seasons, &episodes); err != nil {
		t.Fatalf("read totals: %v", err)
	}
	if seasons != 1 || episodes != 1 {
		t.Errorf("totals = %d seasons, %d episodes, want 1 and 1", seasons, episodes)
	}

	if err := os.Remove(filepath.Join(root, "tv/Show/Season 1/Show - S01E01.mkv")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := cleanupUntilRemoved(t, r, library, quiet); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, series); n != 0 {
		t.Error("a show whose every file is gone stayed in the catalog")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_series WHERE id = $1`, seriesID); n != 0 {
		t.Error("the series row outlived its media row")
	}
}

// Unmounted roots look exactly like an emptied library, so the cleanup stands down
func TestCleanupMissingFilesSkipsAnUnreachableRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setUp func(t *testing.T, library *models.Library, root string)
	}{
		{"a root that is not there at all", func(t *testing.T, library *models.Library, root string) {
			library.Paths = []models.LibraryPath{{Path: "mounted"}, {Path: "unmounted"}}
			touch(t, root, "mounted/.keep")
		}},
		{"a mountpoint whose storage did not come up", func(t *testing.T, library *models.Library, root string) {
			library.Paths = []models.LibraryPath{{Path: "unmounted"}}
			if err := os.MkdirAll(filepath.Join(root, "unmounted"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			allowRemoval(r)
			tc.setUp(t, library, root)
			film := insertMedia(t, r, library, "Film", "movie", "unmounted/Film/Film.mkv")
			markGoneLongAgo(t, r, "unmounted/Film/Film.mkv")
			warned := false
			if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(level, _ string) {
				if level == "warn" {
					warned = true
				}
			})); err != nil {
				t.Fatal(err)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 1 {
				t.Errorf("rows left = %d, want 1", n)
			}
			if !warned {
				t.Error("skipping the cleanup must be logged as a warning")
			}
		})
	}
}

// One share that did not come up must not keep the files of the other share hidden after they came back
func TestReturnedFilesShowAgainWhileAnotherRootIsDown(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "movies"}, {Path: "unmounted"}}
	if err := os.MkdirAll(filepath.Join(root, "unmounted"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, root, "movies/Back/Back.mkv")
	back := insertMedia(t, r, library, "Back", "movie", "movies/Back/Back.mkv")
	gone := insertMedia(t, r, library, "Gone", "movie", "movies/Gone/Gone.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET missing_since = NOW() WHERE media_id = $1`, back); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media SET missing_since = NOW() WHERE id = $1`, back); err != nil {
		t.Fatal(err)
	}

	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1 AND missing_since IS NULL`, back); n != 1 {
		t.Error("the file that came back is still stamped missing")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1 AND missing_since IS NULL`, back); n != 1 {
		t.Error("the entry whose file came back is still hidden")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1 AND missing_since IS NULL`, gone); n != 1 {
		t.Error("a missing file was stamped while a root is down")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1 AND missing_since IS NULL`, gone); n != 1 {
		t.Error("an entry was hidden while a root is down")
	}
}

// Entries hide the moment their last file is gone and show again when it returns
func TestMissingEntriesAreStampedUntilTheRetentionPeriodEnds(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/.keep")
	touch(t, root, "movies/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	hidden := func() int {
		return countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1 AND missing_since IS NOT NULL`, film)
	}
	quiet := jobLogger(func(string, string) {})

	if err := r.cleanupMissingFiles(context.Background(), library, quiet); err != nil {
		t.Fatal(err)
	}
	if hidden() != 0 {
		t.Fatal("an entry whose file is there was hidden")
	}

	if err := os.Remove(filepath.Join(root, "movies/Film.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupMissingFiles(context.Background(), library, quiet); err != nil {
		t.Fatal(err)
	}
	if hidden() != 1 {
		t.Fatal("an entry that lost its last file was not hidden")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 1 {
		t.Fatal("an entry inside its grace period was removed")
	}

	touch(t, root, "movies/Film.mkv")
	if err := r.cleanupMissingFiles(context.Background(), library, quiet); err != nil {
		t.Fatal(err)
	}
	if hidden() != 0 {
		t.Fatal("the entry stayed hidden after its file came back")
	}

	if err := os.Remove(filepath.Join(root, "movies/Film.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := cleanupUntilRemoved(t, r, library, quiet); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 0 {
		t.Fatal("an entry gone past its grace period stayed in the catalog")
	}
}

func TestCleanupMissingFilesKeepsInaccessibleFiles(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/Film/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film/Film.mkv")
	dir := filepath.Join(root, "movies/Film")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := os.Stat(filepath.Join(dir, "Film.mkv")); !os.IsPermission(err) {
		t.Skip("requires filesystem permission enforcement")
	}
	warned := false
	if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(level, _ string) {
		warned = warned || level == "warn"
	})); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 1 {
		t.Fatal("a permission error deleted the film")
	}
	if !warned {
		t.Fatal("an inaccessible file must be logged")
	}
}

// Show discovery descends one grouping level, so a show filed under "Temporada 1" is found
func TestCollectTVShowPathsFindsSeasonFoldersInEveryLanguage(t *testing.T) {
	r, _, root := newFilesystemScanner(t, "tv")
	touch(t, root, "tv/Planet Earth/Season 1/Planet Earth - S01E01.mkv")
	touch(t, root, "tv/Cuentame/Temporada 1/Cuentame - S01E01.mkv")
	touch(t, root, "tv/Montalbano/Stagione 1/Montalbano - S01E01.mkv")
	touch(t, root, "tv/Tatort/Staffel 1/Tatort - S01E01.mkv")
	touch(t, root, "tv/Flat Show/Flat Show - S01E01.mkv")
	touch(t, root, "tv/Flat Show/Flat Show - S01E02.mkv")
	touch(t, root, "tv/Kids/Bluey/Season 1/Bluey - S01E01.mkv")
	touch(t, root, "tv/Kids/Too Deep/Nested/Show/Season 1/Show - S01E01.mkv")

	got := r.collectTVShowPaths(context.Background(), filepath.Join(root, "tv"), 0, jobLogger(func(string, string) {}))
	want := map[string]bool{
		"tv/Planet Earth": true, "tv/Cuentame": true, "tv/Montalbano": true,
		"tv/Tatort": true, "tv/Flat Show": true, "tv/Kids/Bluey": true,
	}
	for _, path := range got {
		rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(path, root), "/"))
		if !want[rel] {
			t.Errorf("unexpected show %s", rel)
		}
		delete(want, rel)
	}
	for rel := range want {
		t.Errorf("show %s was not discovered", rel)
	}
}

func TestCleanupMarksAndUnmarksMissingFiles(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/.keep")
	touch(t, root, "movies/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	missing := func() int {
		return countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1 AND missing_since IS NOT NULL`, film)
	}
	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if missing() != 0 {
		t.Fatal("a present file was marked missing")
	}
	if err := os.Remove(filepath.Join(root, "movies/Film.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if missing() != 1 {
		t.Fatal("a file storage no longer offers was not marked")
	}
	touch(t, root, "movies/Film.mkv")
	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if missing() != 0 {
		t.Fatal("the mark survived the file coming back")
	}
}

// Entries can outlive their file rows and must not sit in every library grid with nothing to play
func TestAnEntryWithoutFileRowsIsHiddenAndThenRemoved(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/.keep")
	touch(t, root, "movies/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	if _, err := r.deps.DB.Exec(`DELETE FROM media_files WHERE media_id = $1`, film); err != nil {
		t.Fatal(err)
	}
	quiet := jobLogger(func(string, string) {})

	if err := r.cleanupMissingFiles(context.Background(), library, quiet); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1 AND missing_since IS NOT NULL`, film); n != 1 {
		t.Fatal("an entry with no file rows left was not hidden")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 1 {
		t.Fatal("an entry was removed inside its grace period")
	}

	if _, err := r.deps.DB.Exec(`UPDATE media SET missing_since = $2 WHERE id = $1`, film,
		time.Now().Add(-400*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupMissingFiles(context.Background(), library, quiet); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, film); n != 0 {
		t.Fatal("an entry with no file rows survived its retention period")
	}
}
