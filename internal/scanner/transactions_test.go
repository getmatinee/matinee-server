// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests catalog preservation when a write fails partway through a scan

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
)

func TestMovieCreationRollsBackWhenFileInsertFails(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	removeFault := dbtest.FailWrites(t, r.deps.DB, "media_files", "INSERT")
	file := scannedFile{path: filepath.Join(root, "Movie.mp4"), size: 123, mtime: 456}
	if created, err := r.ensureMediaForFile(context.Background(), library, file, nil, nil, quietLogger()); err == nil || created {
		t.Fatalf("creation = %v, %v, want failure", created, err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 0 {
		t.Fatalf("failed insertion left %d orphaned items", n)
	}
	removeFault()
	if created, err := r.ensureMediaForFile(context.Background(), library, file, nil, nil, quietLogger()); err != nil || !created {
		t.Fatalf("retry = %v, %v, want success", created, err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media m JOIN media_files mf ON mf.media_id = m.id WHERE m.library_id = $1`, library.ID); n != 1 {
		t.Fatalf("retry produced %d playable entries, want 1", n)
	}
}

func TestConcurrentMovieCreationLeavesOneItem(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	file := scannedFile{path: filepath.Join(root, "Movie.mp4")}
	const scans = 8
	start := make(chan struct{})
	results := make(chan bool, scans)
	var wg sync.WaitGroup
	for range scans {
		wg.Go(func() {
			<-start
			created, _ := r.ensureMediaForFile(context.Background(), library, file, nil, nil, quietLogger())
			results <- created
		})
	}
	close(start)
	wg.Wait()
	close(results)
	created := 0
	for result := range results {
		if result {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d scans created the movie, want 1", created)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE library_id = $1`, library.ID); n != 1 {
		t.Errorf("concurrent inserts left %d items, want 1", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path = 'Movie.mp4'`); n != 1 {
		t.Errorf("concurrent inserts left %d files, want 1", n)
	}
}

func TestMissingFileCleanupRollsBack(t *testing.T) {
	for _, target := range []struct{ table, operation string }{
		{"media_files", "DELETE"}, {"media", "DELETE"}, {"tv_seasons", "DELETE"}, {"tv_seasons", "UPDATE"}, {"tv_series", "UPDATE"},
	} {
		t.Run(target.table, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "tv")
			allowRemoval(r)
			library.Paths = []models.LibraryPath{{Path: "tv"}}
			touch(t, root, "tv/Show/kept.mkv")
			mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
			files := []string{"tv/Show/kept.mkv", "tv/Show/gone.mkv"}
			firstSeason := []string{"tv/Show/kept.mkv"}
			// Season rows are written only when their count changes, so here the season that stays loses an episode
			if target.table == "tv_seasons" && target.operation == "UPDATE" {
				files = append(files, "tv/Show/gone-too.mkv")
				firstSeason = append(firstSeason, "tv/Show/gone-too.mkv")
			}
			for _, path := range files {
				if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, mediaID, path); err != nil {
					t.Fatal(err)
				}
			}
			seedSeason(t, r, seriesID, 1, firstSeason...)
			seedSeason(t, r, seriesID, 2, "tv/Show/gone.mkv")
			markGoneLongAgo(t, r, files[1:]...)
			if target.table == "media" {
				insertMedia(t, r, library, "Gone", "movie", "tv/Gone.mkv")
				markGoneLongAgo(t, r, "tv/Gone.mkv")
			}
			beforeFiles := countRows(t, r, `SELECT COUNT(*) FROM media_files`)
			dbtest.FailWrites(t, r.deps.DB, target.table, target.operation)
			var messages []string
			if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(_, message string) { messages = append(messages, message) })); err == nil {
				t.Error("cleanup must return its write failure to the scan job")
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM media_files`); n != beforeFiles {
				t.Errorf("cleanup left %d files, want original %d", n, beforeFiles)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episodes`); n != len(files) {
				t.Errorf("cleanup left %d episodes, want %d", n, len(files))
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM tv_seasons`); n != 2 {
				t.Errorf("cleanup left %d seasons, want 2", n)
			}
			logs := strings.Join(messages, "\n")
			if !strings.Contains(logs, "injected write failure") || strings.Contains(logs, "Removed ") {
				t.Errorf("cleanup must report failure without reporting removals, got %q", logs)
			}
		})
	}
}

func TestMissingFileCleanupRecountsSurvivingSeason(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	allowRemoval(r)
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	touch(t, root, "tv/Show/kept.mkv")
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	for _, path := range []string{"tv/Show/kept.mkv", "tv/Show/gone.mkv"} {
		if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, mediaID, path); err != nil {
			t.Fatal(err)
		}
	}
	seasonID := seedSeason(t, r, seriesID, 1, "tv/Show/kept.mkv", "tv/Show/gone.mkv")
	markGoneLongAgo(t, r, "tv/Show/gone.mkv")
	if err := r.cleanupMissingFiles(context.Background(), library, jobLogger(func(string, string) {})); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT episode_count FROM tv_seasons WHERE id = $1`, seasonID); n != 1 {
		t.Errorf("season reports %d episodes, want 1", n)
	}
	if n := countRows(t, r, `SELECT total_episodes FROM tv_series WHERE id = $1`, seriesID); n != 1 {
		t.Errorf("series reports %d episodes, want 1", n)
	}
}

// Indexing has committed by the time cleanup runs, so a rejected delete costs the removals and a warning
func TestCleanupFailureKeepsTheScanCompleted(t *testing.T) {
	for _, libraryType := range []string{"movie", "tv", "music", "documentary"} {
		t.Run(libraryType, func(t *testing.T) {
			r, library := newJobScanner(t, 0)
			allowRemoval(r)
			library.LibraryType = libraryType
			touch(t, r.deps.Config.MediaPath, "movies/.keep")
			touch(t, r.deps.Config.MediaPath, "movies/Gone.mkv")
			insertMedia(t, r, library, "Gone", "movie", "movies/Gone.mkv")
			if err := os.Remove(filepath.Join(r.deps.Config.MediaPath, "movies/Gone.mkv")); err != nil {
				t.Fatal(err)
			}
			markGoneLongAgo(t, r, "movies/Gone.mkv")
			job := insertScanJob(t, r, library, "running")
			dbtest.FailWrites(t, r.deps.DB, "media_files", "DELETE")
			r.processJob(job)
			status, logs := jobState(t, r, job.ID)
			if status != "completed" {
				t.Errorf("cleanup failure produced job status %q, want completed\n%s", status, logs)
			}
			if !strings.Contains(logs, "injected write failure") {
				t.Errorf("job log omitted the cleanup error\n%s", logs)
			}
			if strings.Contains(logs, "Removed ") {
				t.Errorf("job log claims removals that were rolled back\n%s", logs)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM media_files`); n != 1 {
				t.Errorf("cleanup failure left %d files, want the original 1", n)
			}
		})
	}
}
