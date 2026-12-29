// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests atomic catalog conversions and history ownership when only some files move

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Otherwise the catalog holds an item that can be neither rescanned nor turned back into files
func TestShowCreationRollsBackWithoutItsSeriesRow(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	touch(t, root, "tv/Rollback Show/Season 1/S01E01.mkv")

	restore := dbtest.FailWrites(t, r.deps.DB, "tv_series", "INSERT")
	if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err == nil {
		t.Log("the scan reported no error, the catalog check below is what matters")
	}
	restore()

	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1 AND title = $2`, library.ID, "Rollback Show"); n != 0 {
		t.Errorf("the item survived without its series row, rows=%d", n)
	}
}

func TestDirectoryConversionSkipsUnnumberedExtras(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "documentary")
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
	touch(t, root, "docs/Show/S01E01.mkv")
	touch(t, root, "docs/Show/Christmas Special.mkv")
	old := insertMedia(t, r, library, "First", "documentary", "docs/Show/S01E01.mkv")
	file := fileIDOf(t, r, old)
	seedMediaAssociations(t, r, old, file)
	series, err := r.ConvertDirToSeries(context.Background(), library, "docs/Show")
	if err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, old); n != 0 {
		t.Fatal("unnumbered extra prevented adoption of the numbered episode")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, file, series); n != 1 {
		t.Fatal("conversion lost the episode history")
	}
}

func TestDirectoryConversionReportsFailureAndRetriesWithoutLosingHistory(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "documentary")
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
	touch(t, root, "docs/Show/S01E01.mkv")
	insertMedia(t, r, library, "First", "documentary", "docs/Show/S01E01.mkv")
	series, err := r.ConvertDirToSeries(context.Background(), library, "docs/Show")
	if err != nil {
		t.Fatal(err)
	}
	touch(t, root, "docs/Show/S01E02.mkv")
	second := insertMedia(t, r, library, "Second", "documentary", "docs/Show/S01E02.mkv")
	file := r.loadKnownFiles(library.ID)["docs/Show/S01E02.mkv"]
	seedMediaAssociations(t, r, second, file.id)
	removeFault := dbtest.FailWrites(t, r.deps.DB, "tv_episodes", "INSERT")
	if _, err := r.ConvertDirToSeries(context.Background(), library, "docs/Show"); err == nil {
		t.Fatal("conversion hid a failed episode")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1 AND media_id = $2`, file.id, second); n != 1 {
		t.Fatal("failed episode was moved without its episode row")
	}
	removeFault()
	for range 2 {
		got, err := r.ConvertDirToSeries(context.Background(), library, "docs/Show")
		if err != nil || got != series {
			t.Fatalf("retry returned %s, %v", got, err)
		}
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episodes WHERE media_file_id IN (SELECT id FROM media_files WHERE media_id = $1)`, series); n != 2 {
		t.Fatalf("retry left %d episodes, want 2", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, file.id, series); n != 1 {
		t.Fatal("retry lost or duplicated watch history")
	}
}

func TestReplacementEpisodeFailurePreservesOriginalShow(t *testing.T) {
	f := newReparentFixture(t)
	removeFault := dbtest.FailWrites(t, f.r.deps.DB, "tv_episodes", "INSERT")
	known := map[string]knownMediaFile{f.r.deps.RelativeFromMediaRoot(f.path): f.file}
	var pending []pendingEpisodeFetch
	added, err := f.r.processTVEpisode(context.Background(), f.library, "New", f.target, f.season, 1, f.path, nil, jobLogger(func(string, string) {}), known, &pending)
	if err == nil || added {
		t.Fatalf("replacement = %v, %v, want failure", added, err)
	}
	if len(pending) != 0 {
		t.Error("uncommitted episodes reached metadata workers")
	}
	if known[f.r.deps.RelativeFromMediaRoot(f.path)].mediaID != f.file.mediaID {
		t.Error("uncommitted ownership reached the scan cache")
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE media_file_id = $1`, f.file.id); n != 1 {
		t.Error("original episode was lost")
	}
	for _, table := range []string{"media_files", "play_events", "user_list_items"} {
		if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.file.mediaID); n != 1 {
			t.Errorf("%s did not roll back", table)
		}
	}
	removeFault()
	if added, err := f.r.processTVEpisode(context.Background(), f.library, "New", f.target, f.season, 1, f.path, nil, jobLogger(func(string, string) {}), known, &pending); err != nil || !added {
		t.Fatalf("retry = %v, %v", added, err)
	}
}

func TestMultiEpisodeReplacementCommitsEveryLink(t *testing.T) {
	f := newReparentFixture(t)
	path := filepath.Join(filepath.Dir(f.path), "New.S01E01E02.mkv")
	if err := os.Rename(f.path, path); err != nil {
		t.Fatal(err)
	}
	rel := f.r.deps.RelativeFromMediaRoot(path)
	if _, err := f.r.deps.DB.Exec(`UPDATE media_files SET file_path = $2 WHERE id = $1`, f.file.id, rel); err != nil {
		t.Fatal(err)
	}
	var pending []pendingEpisodeFetch
	if _, err := f.r.processTVEpisode(context.Background(), f.library, "New", f.target, f.season, 1, path, nil, jobLogger(func(string, string) {}), map[string]knownMediaFile{rel: f.file}, &pending); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE season_id = $1 AND media_file_id = $2`, f.season, f.file.id); n != 2 {
		t.Errorf("%d replacement episodes, want 2", n)
	}
}

func TestSeriesToFlatRollsBackOnWriteFailure(t *testing.T) {
	for _, target := range []struct{ table, operation string }{{"media", "INSERT"}, {"media_files", "UPDATE"}, {"play_events", "UPDATE"}, {"user_list_items", "INSERT"}, {"media", "DELETE"}} {
		t.Run(target.table+target.operation, func(t *testing.T) {
			f := newReparentFixture(t)
			dbtest.FailWrites(t, f.r.deps.DB, target.table, target.operation)
			ids, err := f.r.ConvertSeriesToFlat(context.Background(), f.library, f.file.mediaID)
			if err == nil || len(ids) != 0 {
				t.Fatalf("conversion = %v, %v, want rollback", ids, err)
			}
			if n := countRows(t, f.r, `SELECT COUNT(*) FROM media`); n != 2 {
				t.Errorf("%d items remain, want the original 2", n)
			}
			if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE media_file_id = $1`, f.file.id); n != 1 {
				t.Error("old episode was lost")
			}
			for _, table := range []string{"media_files", "play_events", "user_list_items"} {
				if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.file.mediaID); n != 1 {
					t.Errorf("%s did not roll back", table)
				}
			}
		})
	}
}

func TestSeriesToFlatPreservesHistoryAndType(t *testing.T) {
	f := newReparentFixture(t)
	ids, err := f.r.ConvertSeriesToFlat(context.Background(), f.library, f.file.mediaID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("conversion = %v, %v", ids, err)
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM play_events WHERE media_id = $1 AND media_type = 'documentary' AND last_position_seconds = 30`, ids[0]); n != 1 {
		t.Error("history identity, type or position changed incorrectly")
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE media_file_id = $1`, f.file.id); n != 0 {
		t.Error("series episode survived flat conversion")
	}
}

func TestMusicMoveOnlyCarriesSelectedFileHistory(t *testing.T) {
	for _, fail := range []bool{true, false} {
		t.Run(map[bool]string{true: "rollback", false: "success"}[fail], func(t *testing.T) {
			r, library := newTestScanner(t, "music")
			old := insertMedia(t, r, library, "Old album", "music", "old/one.mp3", "old/two.mp3")
			target := insertMedia(t, r, library, "New album", "music")
			files := r.loadKnownFiles(library.ID)
			first, second := files["old/one.mp3"], files["old/two.mp3"]
			seedMediaAssociations(t, r, old, first.id)
			if _, err := r.deps.DB.Exec(`INSERT INTO play_events (user_id, media_id, media_file_id, media_type) SELECT user_id, $1, $2, 'music' FROM play_events WHERE media_file_id = $3`, old, second.id, first.id); err != nil {
				t.Fatal(err)
			}
			if fail {
				dbtest.FailWrites(t, r.deps.DB, "media_files", "UPDATE")
			}
			err := r.reparentMusicTrack(context.Background(), first, target)
			if (err != nil) != fail {
				t.Fatalf("move error = %v, want failure %v", err, fail)
			}
			owner := target
			if fail {
				owner = old
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, first.id, owner); n != 1 {
				t.Error("moved track history has wrong owner")
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, second.id, old); n != 1 {
				t.Error("unmoved track history changed owner")
			}
			if fail && countRows(t, r, `SELECT COUNT(*) FROM user_list_items WHERE media_id = $1`, target) != 0 {
				t.Error("uncommitted list copy survived")
			}
		})
	}
}

func TestMovieMergeAndDocumentaryAdoptionAreAtomic(t *testing.T) {
	for _, kind := range []string{"movie", "documentary"} {
		for _, fail := range []bool{true, false} {
			t.Run(kind+map[bool]string{true: "_rollback", false: "_success"}[fail], func(t *testing.T) {
				r, library, root := newFilesystemScanner(t, kind)
				old := insertMedia(t, r, library, "Film - part2", "movie", "docs/Film/Film - part2.mkv", "other/kept.mkv")
				var target uuid.UUID
				if kind == "movie" {
					target = insertMedia(t, r, library, "Film - part1", "movie", "docs/Film/Film - part1.mkv")
				} else {
					target, _ = seedSeries(t, r, library, "Film", "docs/Film")
				}
				files := r.loadKnownFiles(library.ID)
				moved, kept := files["docs/Film/Film - part2.mkv"], files["other/kept.mkv"]
				seedMediaAssociations(t, r, old, moved.id)
				if _, err := r.deps.DB.Exec(`INSERT INTO play_events (user_id, media_id, media_file_id, media_type) SELECT user_id, $1, $2, 'movie' FROM play_events WHERE media_file_id = $3`, old, kept.id, moved.id); err != nil {
					t.Fatal(err)
				}
				if fail {
					dbtest.FailWrites(t, r.deps.DB, "user_list_items", "INSERT")
				}
				var err error
				if kind == "movie" {
					parts := groupMovieParts([]string{filepath.Join(root, "docs/Film/Film - part1.mkv"), filepath.Join(root, "docs/Film/Film - part2.mkv")})
					err = r.mergeSplitMovieParts(library, parts.groups(), jobLogger(func(string, string) {}))
				} else {
					_, err = r.adoptFlatMediaIntoSeries(context.Background(), library, filepath.Join(root, "docs/Film"))
				}
				if (err != nil) != fail {
					t.Fatalf("conversion error = %v, want failure %v", err, fail)
				}
				owner := target
				if fail {
					owner = old
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1 AND media_id = $2`, moved.id, owner); n != 1 {
					t.Error("selected file has wrong owner")
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, moved.id, owner); n != 1 {
					t.Error("selected history has wrong owner")
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE id = $1 AND media_id = $2`, kept.id, old); n != 1 {
					t.Error("file outside conversion moved")
				}
				if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND media_id = $2`, kept.id, old); n != 1 {
					t.Error("history outside conversion moved")
				}
			})
		}
	}
}
