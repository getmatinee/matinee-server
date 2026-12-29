// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests file reassignment without losing episode links, memberships or watch history

package scanner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

type reparentFixture struct {
	r       *Scanner
	library *models.Library
	file    knownMediaFile
	path    string
	target  uuid.UUID
	season  uuid.UUID
}

func newReparentFixture(t *testing.T) reparentFixture {
	t.Helper()
	r, library, root := newFilesystemScanner(t, "tv")
	old, oldSeries := seedSeries(t, r, library, "Old", "tv/Old")
	target, targetSeries := seedSeries(t, r, library, "New", "tv/New")
	rel := "tv/New/Season 1/New - S01E01.mkv"
	touch(t, root, rel)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := r.deps.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	fileID := uuid.New()
	exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, $3)`, fileID, old, rel)
	seedSeason(t, r, oldSeries, 1, rel)
	seasonID := seedSeason(t, r, targetSeries, 1)
	seedMediaAssociations(t, r, old, fileID)
	path := filepath.Join(root, rel)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return reparentFixture{r: r, library: library, path: path, target: target, season: seasonID,
		file: knownMediaFile{id: fileID, mediaID: old, hasEpisode: true,
			fileSize: sql.NullInt64{Int64: info.Size(), Valid: true},
			mtime:    sql.NullInt64{Int64: info.ModTime().Unix(), Valid: true}}}
}

func TestSeriesReparentRollsBack(t *testing.T) {
	for _, target := range []struct{ table, operation string }{
		{"media_files", "UPDATE"}, {"tv_episodes", "DELETE"}, {"play_events", "UPDATE"},
		{"user_list_items", "INSERT"}, {"tv_seasons", "DELETE"}, {"media", "DELETE"},
	} {
		t.Run(target.table, func(t *testing.T) {
			f := newReparentFixture(t)
			dbtest.FailWrites(t, f.r.deps.DB, target.table, target.operation)
			known := map[string]knownMediaFile{f.r.deps.RelativeFromMediaRoot(f.path): f.file}
			if err := runScannerTransaction(f.r, func(tx *sql.Tx) error {
				_, err := f.r.ensureSeriesMediaFile(tx, f.target, f.path, nil, known)
				return err
			}); err == nil {
				t.Fatal("reparent failure did not reach the caller")
			}
			for _, table := range []string{"media_files", "play_events", "user_list_items"} {
				if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.file.mediaID); n != 1 {
					t.Errorf("%s lost the original association", table)
				}
				if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.target); n != 0 {
					t.Errorf("%s kept an uncommitted association", table)
				}
			}
			if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE media_file_id = $1`, f.file.id); n != 1 {
				t.Error("episode link was lost")
			}
			if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_seasons`); n != 2 {
				t.Error("original season was lost")
			}
		})
	}
}

func TestUnchangedEpisodeMovesToItsNewShow(t *testing.T) {
	f := newReparentFixture(t)
	known := map[string]knownMediaFile{f.r.deps.RelativeFromMediaRoot(f.path): f.file}
	var pending []pendingEpisodeFetch
	added, err := f.r.processTVEpisode(context.Background(), f.library, "New", f.target, f.season, 1, f.path, nil,
		jobLogger(func(string, string) {}), known, &pending)
	if err != nil || !added {
		t.Fatalf("reparent = %v, %v, want new episode", added, err)
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM media WHERE id = $1`, f.file.mediaID); n != 0 {
		t.Error("empty old show survived")
	}
	for _, table := range []string{"media_files", "play_events", "user_list_items"} {
		if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.target); n != 1 {
			t.Errorf("%s did not follow the file", table)
		}
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM tv_episodes WHERE season_id = $1 AND media_file_id = $2`, f.season, f.file.id); n != 1 {
		t.Error("new episode is not linked")
	}
	if n := countRows(t, f.r, `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1 AND last_position_seconds = 30`, f.file.id); n != 1 {
		t.Error("watch position changed")
	}
	if n := countRows(t, f.r, `SELECT position FROM user_list_items WHERE media_id = $1`, f.target); n != 7 {
		t.Error("list position changed")
	}
	if err := runScannerTransaction(f.r, func(tx *sql.Tx) error { return reparentSeriesFile(tx, f.file, uuid.New()) }); err == nil {
		t.Error("stale ownership snapshot was accepted")
	}
}

func TestReparentKeepsMembershipsOnAShowWithRemainingFiles(t *testing.T) {
	f := newReparentFixture(t)
	var oldSeries uuid.UUID
	if err := f.r.deps.DB.QueryRow(`SELECT id FROM tv_series WHERE media_id = $1`, f.file.mediaID).Scan(&oldSeries); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'tv/Old/kept.mkv')`, f.file.mediaID); err != nil {
		t.Fatal(err)
	}
	seedSeason(t, f.r, oldSeries, 2, "tv/Old/kept.mkv")
	if err := runScannerTransaction(f.r, func(tx *sql.Tx) error { return reparentSeriesFile(tx, f.file, f.target) }); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"user_list_items"} {
		if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.file.mediaID); n != 1 {
			t.Errorf("%s left the surviving show", table)
		}
		if n := countRows(t, f.r, `SELECT COUNT(*) FROM `+table+` WHERE media_id = $1`, f.target); n != 0 {
			t.Errorf("%s was copied from a surviving show", table)
		}
	}
	if n := countRows(t, f.r, `SELECT total_episodes FROM tv_series WHERE id = $1`, oldSeries); n != 1 {
		t.Error("old show was not recounted")
	}
}

func seedMediaAssociations(t *testing.T, r *Scanner, old, fileID uuid.UUID) {
	t.Helper()
	userID, listID := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := r.deps.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, 'watcher', 'watcher@example.test', 'x')`, userID)
	exec(`INSERT INTO play_events (user_id, media_id, media_file_id, media_type, last_position_seconds) VALUES ($1, $2, $3, 'tv_series', 30)`, userID, old, fileID)
	exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'Favorites')`, listID, userID)
	exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, 7)`, listID, old)
}
