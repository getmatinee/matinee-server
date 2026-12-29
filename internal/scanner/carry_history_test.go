// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for handing the watch history of a replaced file to its successor, the progress it must never overwrite and the failure it must survive

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Files a scan indexed while storage does not hold them, the state cleanupMissingFiles leaves behind
func markMissing(t *testing.T, r *Scanner, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := r.deps.DB.Exec(`UPDATE media_files SET missing_since = NOW() WHERE file_path = $1`, path); err != nil {
			t.Fatalf("mark %s missing: %v", path, err)
		}
	}
}

func seedProgress(t *testing.T, r *Scanner, viewer, fileID, mediaID uuid.UUID, mediaType string, position float64) {
	t.Helper()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO playback_state (user_id, media_file_id, current_time_seconds) VALUES ($1, $2, $3)
	`, viewer, fileID, position); err != nil {
		t.Fatalf("playback state: %v", err)
	}
	if _, err := r.deps.DB.Exec(`
		INSERT INTO play_events (user_id, media_id, media_file_id, media_type, last_position_seconds)
		VALUES ($1, $2, $3, $4, $5)
	`, viewer, mediaID, fileID, mediaType, position); err != nil {
		t.Fatalf("play event: %v", err)
	}
}

func fileIDOfPath(t *testing.T, r *Scanner, path string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE file_path = $1`, path).Scan(&id); err != nil {
		t.Fatalf("file %s: %v", path, err)
	}
	return id
}

func positionOf(t *testing.T, r *Scanner, fileID uuid.UUID) float64 {
	t.Helper()
	var position float64
	if err := r.deps.DB.QueryRow(`
		SELECT COALESCE(MAX(current_time_seconds), -1) FROM playback_state WHERE media_file_id = $1
	`, fileID).Scan(&position); err != nil {
		t.Fatalf("position of %s: %v", fileID, err)
	}
	return position
}

// Better encodes are new files with new bytes, so only the season and episode number say it is the same episode
func TestReplacedEpisodeKeepsItsResumePosition(t *testing.T) {
	for _, episodeName := range []string{"S01E01", "S01E01-E02"} {
		t.Run(episodeName, func(t *testing.T) {
			stubFFprobe(t)
			r, library, root := newFilesystemScanner(t, "tv")
			library.Paths = []models.LibraryPath{{Path: "tv"}}
			off := false
			library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}

			old := "tv/Show/Season 1/Show - " + episodeName + " 720p.mkv"
			media, series := seedSeries(t, r, library, "Show", "tv/Show")
			if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (media_id, file_path, file_size, mtime, duration_seconds) VALUES ($1, $2, 7, 1000, $3)
	`, media, old, stubbedDuration); err != nil {
				t.Fatal(err)
			}
			season := seedSeason(t, r, series, 1, old)
			oldFile := fileIDOfPath(t, r, old)
			if episodeName == "S01E01-E02" {
				if _, err := r.deps.DB.Exec(`INSERT INTO tv_episodes (season_id, episode_number, media_file_id, file_path) VALUES ($1, 2, $2, $3)`, season, oldFile, old); err != nil {
					t.Fatal(err)
				}
			}
			viewer := seedViewer(t, r)
			seedProgress(t, r, viewer, oldFile, media, "tv_series", 615)

			replacement := "tv/Show/Season 1/Show - " + episodeName + " 1080p.mkv"
			touch(t, root, replacement)

			if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err != nil {
				t.Fatalf("scan: %v", err)
			}
			var carried []string
			r.carryHistoryToReplacedFiles(context.Background(), library, jobLogger(func(level, message string) {
				if level == "info" {
					carried = append(carried, message)
				}
			}))

			newFile := fileIDOfPath(t, r, replacement)
			if got := positionOf(t, r, newFile); got != 615 {
				t.Errorf("resume position on the replacement = %v, want 615", got)
			}
			if got := positionOf(t, r, oldFile); got != -1 {
				t.Errorf("the replaced file kept a state of %v", got)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1`, newFile); n != 1 {
				t.Errorf("play events on the replacement = %d, want 1", n)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1 AND missing_since IS NOT NULL`, oldFile); n != 0 {
				t.Error("the superseded file row was not removed")
			}
			if len(carried) != 1 || !strings.Contains(carried[0], "1080p") {
				t.Errorf("job log = %q, want one line naming the file that took over", carried)
			}
		})
	}
}

// Removal runs before the replacement pass in one scan, so the grace period keeps the file long enough to hand over its position
func TestTheGracePeriodLeavesAReplacedFileForTheCarryOver(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{MissingRetentionDays: 1} }
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}

	old := "tv/Show/Season 1/Show - S01E01 720p.mkv"
	media, series := seedSeries(t, r, library, "Show", "tv/Show")
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (media_id, file_path, file_size, mtime, duration_seconds) VALUES ($1, $2, 7, 1000, $3)
	`, media, old, stubbedDuration); err != nil {
		t.Fatal(err)
	}
	seedSeason(t, r, series, 1, old)
	oldFile := fileIDOfPath(t, r, old)
	viewer := seedViewer(t, r)
	seedProgress(t, r, viewer, oldFile, media, "tv_series", 615)

	// Files gone longer than the retention period go, and their resume position with them
	expired := "tv/Show/Season 1/Show - S01E09 720p.mkv"
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (media_id, file_path, file_size, mtime, duration_seconds) VALUES ($1, $2, 7, 1000, $3)
	`, media, expired, stubbedDuration); err != nil {
		t.Fatal(err)
	}
	expiredFile := fileIDOfPath(t, r, expired)
	seedProgress(t, r, viewer, expiredFile, media, "tv_series", 120)
	markGoneLongAgo(t, r, expired)

	replacement := "tv/Show/Season 1/Show - S01E01 1080p.mkv"
	touch(t, root, replacement)

	if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1`, oldFile); n != 1 {
		t.Fatal("removal deleted the file before the replacement could take its history")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1`, expiredFile); n != 0 {
		t.Error("a file gone past the retention period was kept because a viewer had watched it")
	}

	r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())
	if got := positionOf(t, r, fileIDOfPath(t, r, replacement)); got != 615 {
		t.Errorf("resume position on the replacement = %v, want 615", got)
	}
}

// Refiled films land in their own folder and item, so only the provider id ties the two together
func TestReplacedFilmKeepsItsResumePositionByProviderID(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	gone := insertMedia(t, r, library, "Heat 720p", "movie", "movies/Heat 720p/Heat.mkv")
	taken := insertMedia(t, r, library, "Heat 2160p", "movie", "movies/Heat 2160p/Heat.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 949 WHERE id IN ($1, $2)`, gone, taken); err != nil {
		t.Fatal(err)
	}
	markMissing(t, r, "movies/Heat 720p/Heat.mkv")
	touch(t, root, "movies/Heat 2160p/Heat.mkv")
	oldFile, newFile := fileIDOf(t, r, gone), fileIDOf(t, r, taken)
	viewer := seedViewer(t, r)
	seedProgress(t, r, viewer, oldFile, gone, "movie", 1234)

	r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())

	if got := positionOf(t, r, newFile); got != 1234 {
		t.Errorf("resume position on the replacement = %v, want 1234", got)
	}
	var eventMedia uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT media_id FROM play_events WHERE media_file_id = $1`, newFile).Scan(&eventMedia); err != nil {
		t.Fatalf("read play event: %v", err)
	}
	if eventMedia != taken {
		t.Errorf("play event still counts against %s, want the item that holds the file", eventMedia)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, gone); n != 0 {
		t.Error("the superseded movie must not remain as an empty catalog entry")
	}
}

func TestReplacedTrackKeepsItsPositionByTrackNumber(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	album := insertMedia(t, r, library, "Album", "music", "music/Album/01 - One.mp3", "music/Album/02 - Two.mp3")
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (media_id, file_path, track_number) VALUES ($1, $2, 2)
	`, album, "music/Album/02 - Two.flac"); err != nil {
		t.Fatal(err)
	}
	markMissing(t, r, "music/Album/02 - Two.mp3")
	touch(t, root, "music/Album/02 - Two.flac")
	oldFile := fileIDOfPath(t, r, "music/Album/02 - Two.mp3")
	newFile := fileIDOfPath(t, r, "music/Album/02 - Two.flac")
	viewer := seedViewer(t, r)
	seedProgress(t, r, viewer, oldFile, album, "music", 42)

	r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())

	if got := positionOf(t, r, newFile); got != 42 {
		t.Errorf("resume position on the new rip = %v, want 42", got)
	}
	if got := positionOf(t, r, fileIDOfPath(t, r, "music/Album/01 - One.mp3")); got != -1 {
		t.Error("the history reached a track of another number")
	}
}

func TestCarryNeverOverwritesProgressTheNewFileHas(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	gone := insertMedia(t, r, library, "Heat 720p", "movie", "movies/Heat 720p/Heat.mkv")
	taken := insertMedia(t, r, library, "Heat 2160p", "movie", "movies/Heat 2160p/Heat.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media SET imdb_id = 'tt0113277' WHERE id IN ($1, $2)`, gone, taken); err != nil {
		t.Fatal(err)
	}
	markMissing(t, r, "movies/Heat 720p/Heat.mkv")
	touch(t, root, "movies/Heat 2160p/Heat.mkv")
	oldFile, newFile := fileIDOf(t, r, gone), fileIDOf(t, r, taken)
	ahead, behind := seedViewer(t, r), seedViewer(t, r)
	seedProgress(t, r, ahead, oldFile, gone, "movie", 300)
	seedProgress(t, r, ahead, newFile, taken, "movie", 900)
	seedProgress(t, r, behind, oldFile, gone, "movie", 500)

	var logged []string
	r.carryHistoryToReplacedFiles(context.Background(), library, jobLogger(func(level, message string) {
		if level != "debug" {
			logged = append(logged, level+" "+message)
		}
	}))

	var kept float64
	if err := r.deps.DB.QueryRow(`
		SELECT current_time_seconds FROM playback_state WHERE media_file_id = $1 AND user_id = $2
	`, newFile, ahead).Scan(&kept); err != nil || kept != 900 {
		t.Errorf("progress of the viewer who watched the replacement = %v, %v, want the 900 it already had", kept, err)
	}
	var carried float64
	if err := r.deps.DB.QueryRow(`
		SELECT current_time_seconds FROM playback_state WHERE media_file_id = $1 AND user_id = $2
	`, newFile, behind).Scan(&carried); err != nil || carried != 500 {
		t.Errorf("progress of the viewer who only watched the old file = %v, %v, want it carried at 500", carried, err)
	}
	if got := positionOf(t, r, oldFile); got != -1 {
		t.Errorf("state left on the replaced file = %v, want none", got)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1`, newFile); n != 3 {
		t.Errorf("play events on the replacement = %d, want all three historical sessions", n)
	}
	if len(logged) != 1 || !strings.HasPrefix(logged[0], "info ") {
		t.Errorf("job log = %q, want the one carried line and no failure", logged)
	}
}

func TestCarryFailureDoesNotFailTheScan(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}

	old := "tv/Show/Season 1/Show - S01E01 720p.mkv"
	media, series := seedSeries(t, r, library, "Show", "tv/Show")
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (media_id, file_path, file_size, mtime, duration_seconds) VALUES ($1, $2, 7, 1000, $3)
	`, media, old, stubbedDuration); err != nil {
		t.Fatal(err)
	}
	seedSeason(t, r, series, 1, old)
	oldFile := fileIDOfPath(t, r, old)
	viewer := seedViewer(t, r)
	seedProgress(t, r, viewer, oldFile, media, "tv_series", 615)
	touch(t, root, "tv/Show/Season 1/Show - S01E01 1080p.mkv")

	if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}
	defer dbtest.FailWrites(t, r.deps.DB, "playback_state", "UPDATE")()
	var warnings []string
	r.carryHistoryToReplacedFiles(context.Background(), library, jobLogger(func(level, message string) {
		if level == "warn" {
			warnings = append(warnings, message)
		}
	}))

	if len(warnings) != 1 || !strings.Contains(warnings[0], "720p") {
		t.Errorf("warnings = %q, want one naming the file whose history stayed behind", warnings)
	}
	if got := positionOf(t, r, oldFile); got != 615 {
		t.Errorf("a rejected carry left the state at %v, want the whole move rolled back", got)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1`, oldFile); n != 1 {
		t.Errorf("play events on the replaced file = %d, want the move rolled back", n)
	}
}

func TestReplacementRequiresTheSameEpisode(t *testing.T) {
	for _, tc := range []struct{ name, old, next string }{
		{"different episode", "Show.S01E01.mkv", "Show.S01E02.mkv"},
		{"different season", "Show.S01E01.mkv", "Show.S02E01.mkv"},
		{"different episode coverage", "Show.S01E01-E02.mkv", "Show.S01E01.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "tv")
			old, next := "tv/Old/"+tc.old, "tv/New/"+tc.next
			gone := insertMedia(t, r, library, "Show old", "tv_series", old)
			taken := insertMedia(t, r, library, "Show new", "tv_series", next)
			if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id=123 WHERE id IN ($1,$2)`, gone, taken); err != nil {
				t.Fatal(err)
			}
			markMissing(t, r, old)
			touch(t, root, next)
			seedProgress(t, r, seedViewer(t, r), fileIDOfPath(t, r, old), gone, "tv_series", 615)
			r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())
			if got := positionOf(t, r, fileIDOfPath(t, r, next)); got != -1 {
				t.Errorf("unrelated episode inherited progress at %v", got)
			}
		})
	}
}

func TestReplacementRejectsAmbiguousEpisodeSlots(t *testing.T) {
	old := []mediaFileRef{{id: uuid.New(), path: "Old/Show.S01E01.mkv"}}
	for _, side := range []string{"source", "destination"} {
		t.Run(side, func(t *testing.T) {
			gone := append([]mediaFileRef{}, old...)
			taken := []mediaFileRef{{id: uuid.New(), path: "New/Show.S01E01.720p.mkv"}}
			duplicate := mediaFileRef{id: uuid.New(), path: "Copy/Show.S01E01.1080p.mkv"}
			if side == "source" {
				gone = append(gone, duplicate)
			} else {
				taken = append(taken, duplicate)
			}
			if got := uniqueCarries(pairReplacementFiles(gone, taken, true, "provider id")); len(got) != 0 {
				t.Fatalf("ambiguous slots paired: %v", got)
			}
		})
	}
}

func TestReplacementCopiesMembershipsWithoutWatchHistory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "rollback"}[fail], func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			old, next := "movies/Old.mkv", "movies/New.mkv"
			gone := insertMedia(t, r, library, "Old", "movie", old)
			taken := insertMedia(t, r, library, "New", "movie", next)
			oldFile, newFile := fileIDOf(t, r, gone), fileIDOf(t, r, taken)
			if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id=949 WHERE id IN($1,$2)`, gone, taken); err != nil {
				t.Fatal(err)
			}
			markMissing(t, r, old)
			touch(t, root, next)
			viewer, list, playlist := seedViewer(t, r), uuid.New(), uuid.New()
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO user_lists(id,user_id,name) VALUES($1,$2,'Keep')`, []any{list, viewer}},
				{`INSERT INTO user_list_items(list_id,media_id,position) VALUES($1,$2,7)`, []any{list, gone}},
				{`INSERT INTO playlists(id,owner_id,name) VALUES($1,$2,'Keep')`, []any{playlist, viewer}},
				{`INSERT INTO playlist_tracks(playlist_id,media_file_id,position,source,external_id) VALUES($1,$2,3,'import','track')`, []any{playlist, oldFile}},
				{`INSERT INTO favorite_tracks(user_id,media_file_id) VALUES($1,$2)`, []any{viewer, oldFile}},
			} {
				if _, err := r.deps.DB.Exec(q.sql, q.args...); err != nil {
					t.Fatal(err)
				}
			}
			if fail {
				defer dbtest.FailWrites(t, r.deps.DB, "favorite_tracks", "INSERT")()
			}
			r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())
			for _, q := range []struct {
				table, column string
				from, to      uuid.UUID
			}{
				{"playlist_tracks", "media_file_id", oldFile, newFile},
				{"favorite_tracks", "media_file_id", oldFile, newFile},
				{"user_list_items", "media_id", gone, taken},
			} {
				wantSource := 1
				if !fail {
					wantSource = 0
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM `+q.table+` WHERE `+q.column+`=$1`, q.from); n != wantSource {
					t.Errorf("source membership lost in %s", q.table)
				}
				want := 1
				if fail {
					want = 0
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM `+q.table+` WHERE `+q.column+`=$1`, q.to); n != want {
					t.Errorf("%s destination rows=%d want=%d", q.table, n, want)
				}
			}
		})
	}
}

func TestReplacementRejectsInvalidOrConflictingProviderIDs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		oldID, newID int
		imdb         string
	}{
		{"unknown id", 0, 0, ""},
		{"conflicting ids", 123, 456, "tt123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			gone := insertMedia(t, r, library, "Old", "movie", "movies/Old.mkv")
			taken := insertMedia(t, r, library, "New", "movie", "movies/New.mkv")
			for _, item := range []struct {
				id       uuid.UUID
				provider int
			}{{gone, tc.oldID}, {taken, tc.newID}} {
				if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id=$1,imdb_id=$2 WHERE id=$3`, item.provider, tc.imdb, item.id); err != nil {
					t.Fatal(err)
				}
			}
			markMissing(t, r, "movies/Old.mkv")
			touch(t, root, "movies/New.mkv")
			seedProgress(t, r, seedViewer(t, r), fileIDOf(t, r, gone), gone, "movie", 42)
			r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())
			if got := positionOf(t, r, fileIDOf(t, r, taken)); got != -1 {
				t.Errorf("unrelated movie inherited progress at %v", got)
			}
		})
	}
}

func TestReplacementCleanupIsAtomicAndRequiresAvailableReplacement(t *testing.T) {
	for _, scenario := range []string{"success", "delete failure", "parent delete failure", "source returned", "replacement unavailable", "root unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			library.Paths = []models.LibraryPath{{Path: "movies"}}
			old, next := "movies/Old.mkv", "movies/New.mkv"
			gone := insertMedia(t, r, library, "Old", "movie", old)
			taken := insertMedia(t, r, library, "New", "movie", next)
			from, to := fileIDOf(t, r, gone), fileIDOf(t, r, taken)
			touch(t, root, next)
			markMissing(t, r, old)
			seedProgress(t, r, seedViewer(t, r), from, gone, "movie", 42)
			if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 949 WHERE id IN ($1, $2)`, gone, taken); err != nil {
				t.Fatal(err)
			}
			if _, err := r.deps.DB.Exec(`INSERT INTO media_file_fingerprints(media_file_id,file_size,mtime_ns,fingerprint) VALUES($1,1,1,'sample')`, from); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "delete failure":
				defer dbtest.FailWrites(t, r.deps.DB, "media_files", "DELETE")()
			case "parent delete failure":
				defer dbtest.FailWrites(t, r.deps.DB, "media", "DELETE")()
			case "source returned":
				touch(t, root, old)
			case "replacement unavailable":
				if err := os.Remove(filepath.Join(root, next)); err != nil {
					t.Fatal(err)
				}
			case "root unavailable":
				library.Paths = append(library.Paths, models.LibraryPath{Path: "disconnected"})
			}
			r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())
			want := 1
			if scenario == "success" {
				want = 0
			}
			for _, query := range []string{
				`SELECT COUNT(*) FROM media_files WHERE id = $1`,
				`SELECT COUNT(*) FROM media_file_fingerprints WHERE media_file_id = $1`,
				`SELECT COUNT(*) FROM playback_state WHERE media_file_id = $1`,
				`SELECT COUNT(*) FROM play_events WHERE media_file_id = $1`,
			} {
				if count := countRows(t, r, query, from); count != want {
					t.Fatalf("%s returned %d, want %d", query, count, want)
				}
			}
			if count := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, gone); count != want {
				t.Fatalf("source catalog entries = %d, want %d", count, want)
			}
			if scenario == "success" && positionOf(t, r, to) != 42 {
				t.Fatal("replacement lost resume position")
			}
			if scenario != "success" && positionOf(t, r, to) != -1 {
				t.Fatal("incomplete replacement transferred state")
			}
		})
	}
}

func TestReplacementPreservesLockedCatalogIdentity(t *testing.T) {
	for _, targetLocked := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("target_locked=%t/rollback=%t", targetLocked, rollback), func(t *testing.T) {
				r, library, root := newFilesystemScanner(t, "movie")
				old, next := "movies/Heat 1080p/Heat.mkv", "movies/Heat 2160p/Heat.mkv"
				original := insertMedia(t, r, library, "My Heat", "movie", old)
				replacement := insertMedia(t, r, library, "Provider Heat", "movie", next)
				from, to := fileIDOf(t, r, original), fileIDOf(t, r, replacement)
				markMissing(t, r, old)
				touch(t, root, next)
				viewer, list, genre := seedViewer(t, r), uuid.New(), uuid.New()
				for _, q := range []struct {
					sql  string
					args []any
				}{
					{`UPDATE media SET metadata_locked=TRUE, overview='My notes', poster_url='/assets/custom.jpg' WHERE id=$1`, []any{original}},
					{`UPDATE media SET metadata_locked=$2 WHERE id=$1`, []any{replacement, targetLocked}},
					{`INSERT INTO genres(id,name) VALUES($1,'Custom genre')`, []any{genre}},
					{`INSERT INTO media_genres(media_id,genre_id) VALUES($1,$2)`, []any{original, genre}},
					{`INSERT INTO user_lists(id,user_id,name) VALUES($1,$2,'Keep')`, []any{list, viewer}},
					{`INSERT INTO user_list_items(list_id,media_id,position) VALUES($1,$2,7)`, []any{list, replacement}},
				} {
					if _, err := r.deps.DB.Exec(q.sql, q.args...); err != nil {
						t.Fatal(err)
					}
				}
				seedProgress(t, r, viewer, from, original, "movie", 1234)
				seedProgress(t, r, viewer, to, replacement, "movie", 1500)
				if rollback {
					defer dbtest.FailWrites(t, r.deps.DB, "media", "DELETE")()
				}
				_, err := r.applyHistoryCarry(context.Background(), historyCarry{from: from, to: to, fromPath: old, toPath: next})
				if (err != nil) != rollback {
					t.Fatalf("carry error = %v", err)
				}
				var owner uuid.UUID
				if err := r.deps.DB.QueryRow(`SELECT media_id FROM media_files WHERE id=$1`, to).Scan(&owner); err != nil {
					t.Fatal(err)
				}
				wantOwner, wantItems := original, 1
				if rollback {
					wantOwner, wantItems = replacement, 2
				}
				if owner != wantOwner {
					t.Fatalf("replacement owner = %s, want %s", owner, wantOwner)
				}
				if countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id=$1`, library.ID) != wantItems {
					t.Fatal("unexpected catalog entry count")
				}
				if positionOf(t, r, to) != 1500 {
					t.Fatal("replacement resume position changed")
				}
				var title, overview, poster string
				var locked bool
				if err := r.deps.DB.QueryRow(`SELECT title,overview,poster_url,metadata_locked FROM media WHERE id=$1`, original).Scan(&title, &overview, &poster, &locked); err != nil {
					t.Fatal(err)
				}
				if title != "My Heat" || overview != "My notes" || poster != "/assets/custom.jpg" || !locked {
					t.Fatal("locked metadata changed")
				}
				if countRows(t, r, `SELECT COUNT(*) FROM media_genres WHERE media_id=$1`, original) != 1 {
					t.Fatal("locked vocabulary lost")
				}
				if !rollback {
					if countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_id=$1`, original) != 2 {
						t.Fatal("history lost while retiring the replacement catalog row")
					}
					if countRows(t, r, `SELECT COUNT(*) FROM user_list_items WHERE list_id=$1 AND media_id=$2`, list, original) != 1 {
						t.Fatal("replacement membership lost")
					}
					if countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id=$1`, from) != 0 {
						t.Fatal("superseded file survived")
					}
				}
			})
		}
	}
}

func TestReplacementDoesNotMergeChangedFileSets(t *testing.T) {
	for _, extraOnSource := range []bool{false, true} {
		t.Run(fmt.Sprint(extraOnSource), func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			old, next := "movies/old.mkv", "movies/new.mkv"
			original := insertMedia(t, r, library, "Original", "movie", old)
			replacement := insertMedia(t, r, library, "Replacement", "movie", next)
			from, to := fileIDOf(t, r, original), fileIDOf(t, r, replacement)
			markMissing(t, r, old)
			touch(t, root, next)
			seedProgress(t, r, seedViewer(t, r), from, original, "movie", 42)
			extraOwner := replacement
			if extraOnSource {
				extraOwner = original
			}
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files(media_id,file_path) VALUES($1,'movies/another-cut.mkv')`, extraOwner); err != nil {
				t.Fatal(err)
			}
			changed, err := r.applyHistoryCarry(context.Background(), historyCarry{from: from, to: to, fromPath: old, toPath: next})
			if err != nil || changed {
				t.Fatalf("ambiguous replacement applied = %t, %v", changed, err)
			}
			if countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id=$1`, library.ID) != 2 || positionOf(t, r, from) != 42 {
				t.Fatal("changed file set lost its identity")
			}
		})
	}
}

func TestReplacementKeepsSeriesParentsAndSeasons(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	original, originalSeries := seedSeries(t, r, library, "Original", "tv/Original")
	replacement, replacementSeries := seedSeries(t, r, library, "Replacement", "tv/Replacement")
	old, next := "tv/Original/S01E01.mkv", "tv/Replacement/S01E01.mkv"
	for _, entry := range []struct {
		media uuid.UUID
		path  string
	}{{original, old}, {replacement, next}} {
		if _, err := r.deps.DB.Exec(`INSERT INTO media_files(media_id,file_path) VALUES($1,$2)`, entry.media, entry.path); err != nil {
			t.Fatal(err)
		}
	}
	originalSeason := seedSeason(t, r, originalSeries, 1, old)
	replacementSeason := seedSeason(t, r, replacementSeries, 1, next)
	from, to := fileIDOf(t, r, original), fileIDOf(t, r, replacement)
	markMissing(t, r, old)
	touch(t, root, next)
	seedProgress(t, r, seedViewer(t, r), from, original, "tv_series", 42)
	if _, err := r.applyHistoryCarry(context.Background(), historyCarry{from: from, to: to, fromPath: old, toPath: next}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id=$1`, library.ID) != 2 ||
		countRows(t, r, `SELECT COUNT(*) FROM tv_seasons WHERE id IN($1,$2)`, originalSeason, replacementSeason) != 2 {
		t.Fatal("episode replacement removed series metadata")
	}
	if countRows(t, r, `SELECT COUNT(*) FROM tv_episodes WHERE season_id=$1`, originalSeason) != 0 ||
		countRows(t, r, `SELECT COUNT(*) FROM tv_episodes WHERE season_id=$1`, replacementSeason) != 1 || positionOf(t, r, to) != 42 {
		t.Fatal("episode or progress transfer is incomplete")
	}
}

func TestADeletedDuplicateAlbumHandsItsHistoryToTheCopyThatStayed(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	gone := insertMedia(t, r, library, "Zeit", "music", "music/Zeit (2022)/01 - Zeit.mp3", "music/Zeit (2022)/02 - Zick Zack.mp3")
	kept := insertMedia(t, r, library, "Zeit", "music", "music/Zeit/01 - Zeit.flac", "music/Zeit/02 - Zick Zack.flac")
	if _, err := r.deps.DB.Exec(`UPDATE media SET audiodb_id = '2382706' WHERE id IN ($1, $2)`, gone, kept); err != nil {
		t.Fatal(err)
	}
	markMissing(t, r, "music/Zeit (2022)/01 - Zeit.mp3", "music/Zeit (2022)/02 - Zick Zack.mp3")
	for _, path := range []string{"music/Zeit/01 - Zeit.flac", "music/Zeit/02 - Zick Zack.flac"} {
		touch(t, root, path)
	}
	viewer := seedViewer(t, r)
	seedProgress(t, r, viewer, fileIDOfPath(t, r, "music/Zeit (2022)/02 - Zick Zack.mp3"), gone, "music", 88)
	listID := uuid.New()
	if _, err := r.deps.DB.Exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'Zeit')`, listID, viewer); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, 0)`, listID, gone); err != nil {
		t.Fatal(err)
	}

	r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())

	if got := positionOf(t, r, fileIDOfPath(t, r, "music/Zeit/02 - Zick Zack.flac")); got != 88 {
		t.Errorf("resume position on the copy that stayed = %v, want 88", got)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, gone); n != 0 {
		t.Error("the deleted copy stayed in the catalog as an empty album")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM user_list_items WHERE media_id = $1`, kept); n != 1 {
		t.Error("the list entry of the deleted copy did not move to the copy that stayed")
	}
}

// Nothing hangs off a file nobody watched, so once its episode plays from another file the row has nothing left to wait for
func TestASwapWithNoHistoryRemovesTheOldRowInTheSameScan(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	old := "tv/Show/Season 1/Show - S01E01 - 720p.mkv"
	writeDistinct(t, root, old)
	writeDistinct(t, root, "tv/Show/Season 1/Show - S01E02 - Second.mkv")
	runScan(t, r, library)
	if err := os.Remove(filepath.Join(root, old)); err != nil {
		t.Fatal(err)
	}
	writeDistinct(t, root, "tv/Show/Season 1/Show - S01E01 - 1080p.mkv")
	runScan(t, r, library)
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = $1`, old); n != 0 {
		t.Error("the superseded row nobody references is still there")
	}

	gone := "tv/Show/Season 1/Show - S01E02 - Second.mkv"
	if err := os.Remove(filepath.Join(root, gone)); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = $1 AND missing_since IS NOT NULL`, gone); n != 1 {
		t.Error("a missing file without a replacement lost its row before the retention period ended")
	}
}

func TestACarryMovesTheStampOfThePlaylistsThatHeldTheOldFile(t *testing.T) {
	for _, scenario := range []string{"carried", "rolled back", "old file returned"} {
		t.Run(scenario, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "music")
			album := insertMedia(t, r, library, "Album", "music", "music/Album/01 - One.mp3", "music/Album/02 - Two.mp3")
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path, track_number) VALUES ($1, $2, 2)`, album, "music/Album/02 - Two.flac"); err != nil {
				t.Fatal(err)
			}
			markMissing(t, r, "music/Album/02 - Two.mp3")
			touch(t, root, "music/Album/02 - Two.flac")
			if scenario == "old file returned" {
				touch(t, root, "music/Album/02 - Two.mp3")
			}
			oldFile := fileIDOfPath(t, r, "music/Album/02 - Two.mp3")
			viewer := seedViewer(t, r)
			holding, other := uuid.New(), uuid.New()
			for playlist, file := range map[uuid.UUID]uuid.UUID{holding: oldFile, other: fileIDOfPath(t, r, "music/Album/01 - One.mp3")} {
				if _, err := r.deps.DB.Exec(`INSERT INTO playlists (id, owner_id, name, updated_at) VALUES ($1, $2, 'Stamp', $3)`,
					playlist, viewer, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
					t.Fatal(err)
				}
				if _, err := r.deps.DB.Exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id, position) VALUES ($1, $2, 0)`, playlist, file); err != nil {
					t.Fatal(err)
				}
			}
			stamp := func(playlist uuid.UUID) time.Time {
				t.Helper()
				var at time.Time
				if err := r.deps.DB.QueryRow(`SELECT updated_at FROM playlists WHERE id = $1`, playlist).Scan(&at); err != nil {
					t.Fatalf("read updated_at: %v", err)
				}
				return at
			}
			before := map[uuid.UUID]time.Time{holding: stamp(holding), other: stamp(other)}
			if scenario == "rolled back" {
				defer dbtest.FailWrites(t, r.deps.DB, "media_files", "DELETE")()
			}

			r.carryHistoryToReplacedFiles(context.Background(), library, quietLogger())

			want := map[uuid.UUID]bool{holding: scenario == "carried", other: false}
			for playlist, moves := range want {
				if moved := !stamp(playlist).Equal(before[playlist]); moved != moves {
					t.Errorf("playlist %s updated_at moved = %v, want %v", playlist, moved, moves)
				}
			}
			heldOld := countRows(t, r, `SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1 AND media_file_id = $2`, holding, oldFile)
			if want := map[bool]int{true: 0, false: 1}[scenario == "carried"]; heldOld != want {
				t.Errorf("the holding playlist keeps %d rows of the old file, want %d", heldOld, want)
			}
		})
	}
}
