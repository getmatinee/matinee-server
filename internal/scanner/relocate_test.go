// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for following moved files, where a row and its watch state survive a rename and an unverified match is never guessed

package scanner

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

func seedViewer(t *testing.T, r *Scanner) uuid.UUID {
	t.Helper()
	userID := uuid.New()
	name := "viewer-" + userID.String()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')
	`, userID, name, name+"@example.test"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() { _, _ = r.deps.DB.Exec(`DELETE FROM users WHERE id = $1`, userID) })
	return userID
}

func fileIDOf(t *testing.T, r *Scanner, mediaID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE media_id = $1`, mediaID).Scan(&id); err != nil {
		t.Fatalf("file of %s: %v", mediaID, err)
	}
	return id
}

func rename(t *testing.T, root, from, to string) {
	t.Helper()
	dest := filepath.Join(root, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Rename(filepath.Join(root, filepath.FromSlash(from)), dest); err != nil {
		t.Fatalf("rename: %v", err)
	}
}

// What the stub ffprobe reports and what a row stores, in seconds
const stubbedDuration = 42

// Reports stubbedDuration for every file, so a scan that probes what it indexes has something to read
func stubFFprobe(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell ffprobe fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"format\":{\"duration\":\"%d\"},\"streams\":[]}'\n", stubbedDuration)
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Stores the size, mtime and duration the file has on disk, the way a completed scan leaves the row
func storeStat(t *testing.T, r *Scanner, root, rel string, fileID uuid.UUID) {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`
		UPDATE media_files SET file_size = $2, mtime = $3, duration_seconds = $4 WHERE id = $1
	`, fileID, info.Size(), info.ModTime().Unix(), stubbedDuration); err != nil {
		t.Fatal(err)
	}

	fingerprint, err := fingerprintFile(context.Background(), filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO media_file_fingerprints(media_file_id,file_size,mtime_ns,fingerprint) VALUES($1,$2,$3,$4)
 ON CONFLICT(media_file_id) DO UPDATE SET file_size=EXCLUDED.file_size,mtime_ns=EXCLUDED.mtime_ns,fingerprint=EXCLUDED.fingerprint`, fileID, fingerprint.size, fingerprint.mtime, fingerprint.value); err != nil {
		t.Fatal(err)
	}
}

func storedPath(t *testing.T, r *Scanner, fileID uuid.UUID) string {
	t.Helper()
	var path string
	if err := r.deps.DB.QueryRow(`SELECT file_path FROM media_files WHERE id = $1`, fileID).Scan(&path); err != nil {
		t.Fatalf("read: %v", err)
	}
	return path
}

func quietLogger() jobLogger {
	return jobLogger(func(string, string) {})
}

func TestRelocateFollowsARenamedFile(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/Old Name/Old Name.mkv")
	film := insertMedia(t, r, library, "Old Name", "movie", "movies/Old Name/Old Name.mkv")
	fileID := fileIDOf(t, r, film)
	storeStat(t, r, root, "movies/Old Name/Old Name.mkv", fileID)
	viewer := seedViewer(t, r)
	if _, err := r.deps.DB.Exec(`
		INSERT INTO playback_state (user_id, media_file_id, current_time_seconds) VALUES ($1, $2, 1234)
	`, viewer, fileID); err != nil {
		t.Fatalf("playback state: %v", err)
	}
	rename(t, root, "movies/Old Name/Old Name.mkv", "movies/New Name (2001)/New Name (2001).mkv")

	if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if err := r.scanGenericLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}

	if path := storedPath(t, r, fileID); path != "movies/New Name (2001)/New Name (2001).mkv" {
		t.Errorf("file_path = %q, want the new location", path)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 1 {
		t.Errorf("%d media rows, want no second film for the renamed file", n)
	}
	var position float64
	if err := r.deps.DB.QueryRow(`SELECT current_time_seconds FROM playback_state WHERE media_file_id = $1`, fileID).Scan(&position); err != nil || position != 1234 {
		t.Errorf("playback state after the rename = %v, %v, want the resume position kept", position, err)
	}
}

// Keeps series, seasons, episodes, history and probe receipt, and a rejected write rolls the whole move back
func TestRelocateFollowsARenamedShowFolder(t *testing.T) {
	for _, retentionDays := range []int{0, 1} {
		t.Run(map[int]string{0: "preserve missing", 1: "remove missing"}[retentionDays], func(t *testing.T) {
			stubFFprobe(t)
			r, library, root := newFilesystemScanner(t, "tv")
			r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{MissingRetentionDays: retentionDays} }
			library.Paths = []models.LibraryPath{{Path: "tv"}}
			old := "tv/Old/Season 1/S01E01.mkv"
			touch(t, root, old)
			media, series := seedSeries(t, r, library, "Old", "tv/Old")
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, media, old); err != nil {
				t.Fatal(err)
			}
			season := seedSeason(t, r, series, 1, old)
			if _, err := r.deps.DB.Exec(`UPDATE tv_seasons SET folder_path = 'tv/Old/Season 1' WHERE id = $1`, season); err != nil {
				t.Fatal(err)
			}
			file := fileIDOf(t, r, media)
			storeStat(t, r, root, old, file)
			if _, err := r.deps.DB.Exec(`INSERT INTO media_file_probes (media_file_id, file_size, mtime) SELECT id, file_size, mtime FROM media_files WHERE id = $1`, file); err != nil {
				t.Fatal(err)
			}
			seedMediaAssociations(t, r, media, file)
			rename(t, root, "tv/Old", "tv/New")

			reject := dbtest.FailWrites(t, r.deps.DB, "tv_episodes", "UPDATE")
			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err == nil {
				t.Fatal("partial relink succeeded")
			}
			var seriesRoot string
			if err := r.deps.DB.QueryRow(`SELECT root_path FROM tv_series WHERE id = $1`, series).Scan(&seriesRoot); err != nil || seriesRoot != "tv/Old" {
				t.Fatalf("series root did not roll back: %s, %v", seriesRoot, err)
			}
			reject()

			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
				t.Fatal(err)
			}
			if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
				t.Fatal(err)
			}
			off := false
			library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
			if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err != nil {
				t.Fatal(err)
			}
			if countRows(t, r, `SELECT COUNT(*) FROM tv_series`) != 1 {
				t.Fatal("discovery duplicated the renamed show")
			}
			known := r.loadKnownFiles(library.ID)
			moved, ok := known["tv/New/Season 1/S01E01.mkv"]
			if !ok || moved.id != file || len(known) != 1 {
				t.Fatalf("file identities changed: %+v", known)
			}
			if !moved.probed {
				t.Error("the probe receipt did not follow the file")
			}
			if err := r.deps.DB.QueryRow(`SELECT root_path FROM tv_series WHERE id = $1`, series).Scan(&seriesRoot); err != nil || seriesRoot != "tv/New" {
				t.Fatalf("series root = %s, %v", seriesRoot, err)
			}
			var seasonPath string
			if err := r.deps.DB.QueryRow(`SELECT folder_path FROM tv_seasons WHERE id = $1`, season).Scan(&seasonPath); err != nil || seasonPath != "tv/New/Season 1" {
				t.Fatalf("season path = %s, %v", seasonPath, err)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_id = $1`, media); n != 1 {
				t.Fatal("rename lost history")
			}
		})
	}
}

func TestMovedFolderIsTheTopmostRenamedOne(t *testing.T) {
	for _, tc := range []struct{ old, next, from, to string }{
		{"tv/Old/Season 1/S01E01.mkv", "tv/New/Season 1/S01E01.mkv", "tv/Old", "tv/New"},
		{"tv/Show/Season 1/S01E01.mkv", "tv/Show/Staffel 1/S01E01.mkv", "tv/Show/Season 1", "tv/Show/Staffel 1"},
		{"movies/Old/old.mkv", "movies/New/new.mkv", "movies/Old", "movies/New"},
		{"movies/Film/old.mkv", "movies/Film/new.mkv", "", ""},
		{"loose.mkv", "Film/loose.mkv", "", ""},
	} {
		got, ok := movedFolder(tc.old, tc.next)
		if ok != (tc.from != "") || ok && (got.from != tc.from || got.to != tc.to) {
			t.Errorf("%s to %s moved %q to %q, %v", tc.old, tc.next, got.from, got.to, ok)
		}
	}
}

func TestPicturesFollowARenamedShowFolder(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	episode := "tv/Old & Gold/Season 1/S01E01.mkv"
	for _, name := range []string{episode, "tv/Old & Gold/poster.jpg", "tv/Old & Gold/Season 1/S01E01-thumb.jpg", "tv/Other/fanart.jpg"} {
		touch(t, root, name)
	}
	media, series := seedSeries(t, r, library, "Old", "tv/Old & Gold")
	if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, media, episode); err != nil {
		t.Fatal(err)
	}
	season := seedSeason(t, r, series, 1, episode)
	storeStat(t, r, root, episode, fileIDOf(t, r, media))
	address := func(path string) string { return assetURLPrefix + url.QueryEscape(path) }
	poster, gone, online := address("tv/Old & Gold/poster.jpg"), address("tv/Old & Gold/season01.jpg"), "https://image.example/fanart.jpg"
	viewer := seedViewer(t, r)
	for query, args := range map[string][]any{
		`UPDATE media SET poster_url = $2, backdrop_url = $3 WHERE id = $1`:                            {media, poster, online},
		`UPDATE tv_seasons SET poster_url = $2 WHERE id = $1`:                                          {season, gone},
		`UPDATE tv_episodes SET still_url = $2 WHERE season_id = $1`:                                   {season, address("tv/Old & Gold/Season 1/S01E01-thumb.jpg")},
		`INSERT INTO playlists (owner_id, name, cover_url) VALUES ($1, 'Copied', $2)`:                  {viewer, poster},
		`INSERT INTO playlists (owner_id, name, cover_url) VALUES ($1, 'Other', '/api/assets?path=x')`: {viewer},
	} {
		if _, err := r.deps.DB.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	rename(t, root, "tv/Old & Gold", "tv/New (2001)")

	if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}

	for query, want := range map[string]string{
		`SELECT poster_url FROM media`:                          address("tv/New (2001)/poster.jpg"),
		`SELECT backdrop_url FROM media`:                        online,
		`SELECT poster_url FROM tv_seasons`:                     gone,
		`SELECT still_url FROM tv_episodes`:                     address("tv/New (2001)/Season 1/S01E01-thumb.jpg"),
		`SELECT cover_url FROM playlists WHERE name = 'Copied'`: address("tv/New (2001)/poster.jpg"),
		`SELECT cover_url FROM playlists WHERE name = 'Other'`:  "/api/assets?path=x",
	} {
		var got string
		if err := r.deps.DB.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q, %v, want %q", query, got, err, want)
		}
	}
}

// Guessing wrong would hang one viewer's progress on another film, so the scan carries on and says why
func TestRelocateRefusesAnAmbiguousMatch(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/A/A.mkv")
	touch(t, root, "movies/B/B.mkv")
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, rel := range []string{"movies/A/A.mkv", "movies/B/B.mkv"} {
		if err := os.Chtimes(filepath.Join(root, rel), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	gone := insertMedia(t, r, library, "Gone", "movie", "movies/Gone/Gone.mkv")
	fileID := fileIDOf(t, r, gone)
	if _, err := r.deps.DB.Exec(`
		UPDATE media_files SET file_size = 1, mtime = $2, duration_seconds = $3 WHERE id = $1
	`, fileID, stamp.Unix(), stubbedDuration); err != nil {
		t.Fatalf("stat: %v", err)
	}

	storeStat(t, r, root, "movies/A/A.mkv", fileID)
	var warnings []string
	if err := r.relocateMovedFiles(context.Background(), library, jobLogger(func(level, message string) {
		if level == "warn" {
			warnings = append(warnings, message)
		}
	})); err != nil {
		t.Fatalf("an ambiguous match failed the scan: %v", err)
	}
	if path := storedPath(t, r, fileID); path != "movies/Gone/Gone.mkv" {
		t.Errorf("an ambiguous file was followed to %q", path)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Gone.mkv") {
		t.Errorf("warnings = %q, want one naming the file", warnings)
	}
}

func TestRelocateRefusesDifferentContentWithTheSameSizeAndAge(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	old, next := "movies/Original.mkv", "movies/Unrelated.mkv"
	touch(t, root, old)
	media := insertMedia(t, r, library, "Original", "movie", old)
	file := fileIDOf(t, r, media)
	storeStat(t, r, root, old, file)
	stat, err := os.Stat(filepath.Join(root, old))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, old)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, next), []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, next), stat.ModTime(), stat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if got := storedPath(t, r, file); got != old {
		t.Fatalf("different bytes inherited history at %s", got)
	}
}

// Size and age cannot prove a rename when no fingerprint was stored
func TestRelocationRefusesARowWithoutAFingerprint(t *testing.T) {
	for _, age := range []string{"modification time kept", "modification time changed", "modification time unknown"} {
		t.Run(age, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			library.Paths = []models.LibraryPath{{Path: "movies"}}
			touch(t, root, "movies/Old/Old.mkv")
			film := insertMedia(t, r, library, "Old", "movie", "movies/Old/Old.mkv")
			fileID := fileIDOf(t, r, film)
			storeStat(t, r, root, "movies/Old/Old.mkv", fileID)
			rename(t, root, "movies/Old/Old.mkv", "movies/New/New.mkv")

			mtime := sql.NullInt64{}
			switch age {
			case "modification time kept":
				info, err := os.Stat(filepath.Join(root, filepath.FromSlash("movies/New/New.mkv")))
				if err != nil {
					t.Fatal(err)
				}
				mtime = sql.NullInt64{Int64: info.ModTime().Unix(), Valid: true}
			case "modification time changed":
				mtime = sql.NullInt64{Int64: 1000, Valid: true}
			}
			if _, err := r.deps.DB.Exec(`
				UPDATE media_files SET mtime = $2 WHERE id = $1
			`, fileID, mtime); err != nil {
				t.Fatal(err)
			}

			if _, err := r.deps.DB.Exec(`DELETE FROM media_file_fingerprints WHERE media_file_id=$1`, fileID); err != nil {
				t.Fatal(err)
			}
			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
				t.Fatal(err)
			}
			if path := storedPath(t, r, fileID); path != "movies/Old/Old.mkv" {
				t.Fatalf("a row without a fingerprint was followed to %q", path)
			}
		})
	}
}

// The stored path takes the spelling the disk uses, since the bytes fingerprint identically
func TestRelocateFollowsASpellingChange(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	nfd := norm.NFD.String("movies/Amélie/Amélie.mkv")
	nfc := norm.NFC.String("movies/Amélie/Amélie.mkv")
	touch(t, root, nfc)
	film := insertMedia(t, r, library, "Amelie", "movie", nfd)
	fileID := fileIDOf(t, r, film)
	storeStat(t, r, root, nfc, fileID)

	if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}

	path := storedPath(t, r, fileID)
	if path != nfc {
		t.Errorf("file_path = %q, want the on-disk spelling %q", path, nfc)
	}
	if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, path)); err != nil {
		t.Errorf("the stored path cannot be opened: %v", err)
	}
}

func TestSpellingChangeRollsBackBothPaths(t *testing.T) {
	for _, table := range []string{"media_files", "tv_episodes"} {
		t.Run(table, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "tv")
			library.Paths = []models.LibraryPath{{Path: "tv"}}
			old := norm.NFD.String("tv/Amélie/Season 1/S01E01.mkv")
			current := norm.NFC.String("tv/Amélie/Season 1/S01E01.mkv")
			touch(t, root, current)
			mediaID, seriesID := seedSeries(t, r, library, "Amelie", norm.NFD.String("tv/Amélie"))
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path, file_size) VALUES ($1, $2, 1)`, mediaID, old); err != nil {
				t.Fatal(err)
			}
			seedSeason(t, r, seriesID, 1, old)
			id := fileIDOf(t, r, mediaID)
			storeStat(t, r, root, current, id)
			remove := dbtest.FailWrites(t, r.deps.DB, table, "UPDATE")
			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err == nil {
				t.Fatal("rejected path update succeeded")
			}
			var filePath, episodePath string
			if err := r.deps.DB.QueryRow(`SELECT mf.file_path, te.file_path FROM media_files mf JOIN tv_episodes te ON te.media_file_id = mf.id WHERE mf.id = $1`, id).Scan(&filePath, &episodePath); err != nil {
				t.Fatal(err)
			}
			if filePath != old || episodePath != old {
				t.Fatal("path update committed partially")
			}
			remove()
			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
				t.Fatal(err)
			}
			if err := r.deps.DB.QueryRow(`SELECT mf.file_path, te.file_path FROM media_files mf JOIN tv_episodes te ON te.media_file_id = mf.id WHERE mf.id = $1`, id).Scan(&filePath, &episodePath); err != nil {
				t.Fatal(err)
			}
			if filePath != current || episodePath != current {
				t.Fatal("retry did not persist both paths")
			}
		})
	}
}

func TestSpellingChangePreservesInaccessibleAndChangedFiles(t *testing.T) {
	for _, inaccessible := range []bool{false, true} {
		t.Run(map[bool]string{false: "different_size", true: "permission_error"}[inaccessible], func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "movie")
			library.Paths = []models.LibraryPath{{Path: "movies"}}
			old, current := norm.NFD.String("movies/Amélie/Film.mkv"), norm.NFC.String("movies/Amélie/Film.mkv")
			touch(t, root, current)
			film := insertMedia(t, r, library, "Amelie", "movie", old)
			size := 2
			if inaccessible {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("requires Unix permission enforcement")
				}
				touch(t, root, old)
				dir := filepath.Join(root, filepath.Dir(old))
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
				size = 1
			}
			if _, err := r.deps.DB.Exec(`UPDATE media_files SET file_size = $2 WHERE media_id = $1`, film, size); err != nil {
				t.Fatal(err)
			}
			if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
				t.Fatal(err)
			}
			if stored := storedPath(t, r, fileIDOf(t, r, film)); stored != old {
				t.Fatal("unverified spelling changed file identity")
			}
		})
	}
}

func TestRelocationSkipsAnUnavailableRoot(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "offline"}, {Path: "online"}}
	touch(t, root, "offline/Film.mkv")
	media := insertMedia(t, r, library, "Film", "movie", "offline/Film.mkv")
	storeStat(t, r, root, "offline/Film.mkv", fileIDOf(t, r, media))
	if err := os.Rename(filepath.Join(root, "offline"), filepath.Join(root, "unmounted")); err != nil {
		t.Fatal(err)
	}
	touch(t, root, "online/Copy.mkv")
	if err := r.relocateMovedFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if r.loadKnownFiles(library.ID)["offline/Film.mkv"].mediaID != media {
		t.Fatal("unavailable root was treated as a rename")
	}
}

func TestRelocationLeavesAFileStillBeingWritten(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	film := insertMedia(t, r, library, "Old", "movie", "movies/Old.mkv")
	fileID := fileIDOf(t, r, film)
	touch(t, root, "movies/New.mkv")
	moves := map[string]fileMove{"movies/Old.mkv": {id: fileID, mediaID: film, path: "movies/New.mkv", size: 1, mtime: 42}}
	warned := false
	if err := r.applyFileMoves(context.Background(), library.ID, moves, jobLogger(func(level, _ string) { warned = warned || level == "warn" })); err != nil {
		t.Fatal(err)
	}
	if len(moves) != 0 || !warned {
		t.Fatalf("a changed target was applied: %v, warned %v", moves, warned)
	}
	if path := storedPath(t, r, fileID); path != "movies/Old.mkv" {
		t.Fatalf("row moved to %s", path)
	}
}

func TestWalkSkipsWhatItCannotReadAndWarns(t *testing.T) {
	root := t.TempDir()
	touch(t, root, "Good/Film.mkv")
	if err := os.Symlink(filepath.Join(root, "missing-target.mkv"), filepath.Join(root, "Good/Broken.mkv")); err != nil {
		t.Fatal(err)
	}
	var seen, warnings []string
	err := walkIndexableFiles(context.Background(), "movie", root, jobLogger(func(level, message string) {
		if level == "warn" {
			warnings = append(warnings, message)
		}
	}), func(path string, _ os.FileInfo) { seen = append(seen, strings.TrimPrefix(path, root)) })
	if err != nil {
		t.Fatalf("a dangling link failed the walk: %v", err)
	}
	if len(seen) != 1 || seen[0] != "/Good/Film.mkv" {
		t.Errorf("walk yielded %v, want the readable file", seen)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Broken.mkv") {
		t.Errorf("warnings = %q, want one naming the link", warnings)
	}
}

func TestWalkStopsOnCancellation(t *testing.T) {
	root := t.TempDir()
	touch(t, root, "Film.mkv")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := walkIndexableFiles(ctx, "movie", root, quietLogger(), func(string, os.FileInfo) {}); err != context.Canceled {
		t.Fatalf("cancelled walk = %v", err)
	}
}

func TestScanInventoryIsWalkedOncePerJob(t *testing.T) {
	root := t.TempDir()
	touch(t, root, "Film.mkv")
	ctx := context.WithValue(context.Background(), scanDiscoveryKey{}, &scanDiscovery{dirs: map[string][]os.DirEntry{}, walks: map[string][]discoveredFile{}})
	collect := func(ctx context.Context) int {
		count := 0
		if err := walkIndexableFiles(ctx, "movie", root, quietLogger(), func(string, os.FileInfo) { count++ }); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if n := collect(ctx); n != 1 {
		t.Fatalf("initial discovery: %d", n)
	}
	touch(t, root, "Later.mkv")
	if n := collect(ctx); n != 1 {
		t.Fatalf("same-job inventory was walked again: %d", n)
	}
	if n := collect(context.Background()); n != 2 {
		t.Fatalf("next scan did not see changes: %d", n)
	}
}

func TestScanCompletesWithAnUnreadableSubfolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix permission enforcement")
	}
	r, library := newJobScanner(t, 1)
	root := r.deps.Config.MediaPath
	touch(t, root, "movies/Locked/Locked.mkv")
	dir := filepath.Join(root, "movies/Locked")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	job := insertScanJob(t, r, library, "running")
	r.processJob(job)
	status, logs := jobState(t, r, job.ID)
	if status != "completed" {
		t.Fatalf("job status = %q, want completed\n%s", status, logs)
	}
	if !strings.Contains(logs, "Locked") {
		t.Errorf("job log does not mention the skipped folder\n%s", logs)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 1 {
		t.Errorf("%d items indexed, want the readable film", n)
	}
}

// Following either would be a guess, and media_files.file_path is unique anyway
func TestRelocationRefusesADestinationTwoRowsWant(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	nfc := norm.NFC.String("movies/Amélie/Amélie.mkv")
	touch(t, root, nfc)
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(nfc)))
	if err != nil {
		t.Fatal(err)
	}
	spelling := insertMedia(t, r, library, "Amelie", "movie", norm.NFD.String("movies/Amélie/Amélie.mkv"))
	sameSize := insertMedia(t, r, library, "Gone", "movie", "movies/Gone.mkv")
	spellingFile, sameSizeFile := fileIDOf(t, r, spelling), fileIDOf(t, r, sameSize)
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET file_size = $2 WHERE id = $1`, spellingFile, info.Size()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`
		UPDATE media_files SET file_size = $2, mtime = $3, duration_seconds = $4 WHERE id = $1
	`, sameSizeFile, info.Size(), info.ModTime().Unix(), stubbedDuration); err != nil {
		t.Fatal(err)
	}

	storeStat(t, r, root, nfc, spellingFile)
	storeStat(t, r, root, nfc, sameSizeFile)
	var warnings []string
	if err := r.relocateMovedFiles(context.Background(), library, jobLogger(func(level, message string) {
		if level == "warn" {
			warnings = append(warnings, message)
		}
	})); err != nil {
		t.Fatalf("a contested destination failed the scan: %v", err)
	}
	if path := storedPath(t, r, spellingFile); path != norm.NFD.String("movies/Amélie/Amélie.mkv") {
		t.Errorf("spelling correction took a contested file, path = %q", path)
	}
	if path := storedPath(t, r, sameSizeFile); path != "movies/Gone.mkv" {
		t.Errorf("same-size match took a contested file, path = %q", path)
	}
	if len(warnings) != 2 {
		t.Errorf("warnings = %q, want one per refused row", warnings)
	}
}

// Two shows in one root make discovery pick at random, and every scan would move the files back and forth
func TestRelocationLeavesAShowRootAnotherShowHolds(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	moved := "tv/Shared/Season 1/S01E01.mkv"
	touch(t, root, moved)
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(moved)))
	if err != nil {
		t.Fatal(err)
	}
	gone, goneSeries := seedSeries(t, r, library, "Gone", "tv/Gone")
	if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path, file_size, mtime, duration_seconds) VALUES ($1, $2, $3, $4, $5)`,
		gone, "tv/Gone/Season 1/S01E01.mkv", info.Size(), info.ModTime().Unix(), stubbedDuration); err != nil {
		t.Fatal(err)
	}
	seedSeason(t, r, goneSeries, 1, "tv/Gone/Season 1/S01E01.mkv")
	seedSeries(t, r, library, "Shared", "tv/Shared")
	storeStat(t, r, root, moved, fileIDOf(t, r, gone))

	var warned bool
	if err := r.relocateMovedFiles(context.Background(), library, jobLogger(func(level, _ string) {
		warned = warned || level == "warn"
	})); err != nil {
		t.Fatal(err)
	}
	if path := storedPath(t, r, fileIDOf(t, r, gone)); path != moved {
		t.Errorf("the file did not follow, path = %q", path)
	}
	var root2 string
	if err := r.deps.DB.QueryRow(`SELECT root_path FROM tv_series WHERE id = $1`, goneSeries).Scan(&root2); err != nil {
		t.Fatal(err)
	}
	if root2 != "tv/Gone" {
		t.Errorf("two shows now claim one root, moved show sits at %q", root2)
	}
	if !warned {
		t.Error("taking a claimed root must be reported")
	}
}

// Replaying a partial inventory to discovery would silently leave the unread files out of the catalog
func TestPartialWalkIsNotCached(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "partial"}[broken], func(t *testing.T) {
			root := t.TempDir()
			touch(t, root, "Good/Film.mkv")
			if broken {
				if err := os.Symlink(filepath.Join(root, "missing-target.mkv"), filepath.Join(root, "Good/Broken.mkv")); err != nil {
					t.Fatal(err)
				}
			}
			cache := &scanDiscovery{dirs: map[string][]os.DirEntry{}, walks: map[string][]discoveredFile{}}
			ctx := context.WithValue(context.Background(), scanDiscoveryKey{}, cache)
			if err := walkIndexableFiles(ctx, "movie", root, quietLogger(), func(string, os.FileInfo) {}); err != nil {
				t.Fatal(err)
			}
			if _, cached := cache.walks["movie|"+root]; cached == broken {
				t.Fatalf("walk cached = %v for a broken entry = %v", cached, broken)
			}
		})
	}
}

func TestNamesAnotherEpisode(t *testing.T) {
	for _, tc := range []struct {
		name, old, next string
		want            bool
	}{
		{"a corrected episode number", "Show/Season 1/Show - S01E01.mkv", "Show/Season 1/Show - S01E02.mkv", true},
		{"a second episode added to the name", "Show/Season 1/Show - S01E01.mkv", "Show/Season 1/Show - S01E01E02.mkv", true},
		{"a corrected season", "Show/Season 1/Show - S01E01.mkv", "Show/Season 2/Show - S02E01.mkv", true},
		{"another season folder for a name without a season", "Show/Season 1/Episode 3.mkv", "Show/Season 2/Episode 3.mkv", true},
		{"a tidier name", "Show/Season 1/show.s01e01.1080p.mkv", "Show/Season 01/Show - S01E01 - The Title.mkv", false},
		{"another way to write the number", "Show/Season 1/Show - 1x01.mkv", "Show/Season 1/Show - S01E01.mkv", false},
		{"out of a season folder", "Show/Season 1/Show - S01E01.mkv", "Show/Show - S01E01.mkv", false},
		{"a renamed show", "Old/Season 1/Old - S01E01.mkv", "New/Season 1/New - S01E01.mkv", false},
		{"a name that states nothing", "Show/Season 1/Show - S01E01.mkv", "Show/Season 1/The Title.mkv", false},
	} {
		if got := namesAnotherEpisode(tc.old, tc.next); got != tc.want {
			t.Errorf("%s: another episode = %v, want %v", tc.name, got, tc.want)
		}
	}
}
