// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Search spellings stay equal across the Go query keys, database functions and rebuilt track index

package database

import (
	"strings"
	"testing"
)

func TestSearchKeysAgreeWithDatabaseAndKeepIdentityFold(t *testing.T) {
	db := openScratch(t)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ value, key string }{
		{"Die gro\u00dfe Stra\u00dfe", "die grosse strasse"},
		{"GRO\u1e9eE STRA\u1e9eE", "grosse strasse"},
		{"\u00c4rzte", "arzte"},
		{"Aerzte", "arzte"},
		{"\u00dcberl\u00e4ufer", "uberlaufer"},
		{"Ueberlaeufer", "uberlaufer"},
		{"Am\u00e9lie", "amelie"},
		{"Ame\u0301lie", "amelie"},
		{"\u0152uvre \u00c6on S\u00f8ren \u0141ukasz", "ouvre aon soren lukasz"},
		{"Schindler\u2019s Liste", "schindlers liste"},
		{"Schindler's Liste", "schindlers liste"},
		{"Spider\u2013Man", "spider man"},
		{"Spider\u2011Man", "spider man"},
		{" The\u00a0\u2009Matrix\t\n ", "the matrix"},
		{"100% Under_score", "100% under_score"},
		{"\u1e2fstanbul", "istanbul"},
		{"Rock & Roll", "rock & roll"},
	}
	for _, tc := range cases {
		if got := SearchKey(tc.value); got != tc.key {
			t.Errorf("Go key %q = %q, want %q", tc.value, got, tc.key)
		}
		var key, fold string
		if err := db.QueryRow(`SELECT matinee_search_key($1), `+SQLDialect().Fold("$1"), tc.value).Scan(&key, &fold); err != nil {
			t.Fatal(err)
		}
		if key != tc.key {
			t.Errorf("database key %q = %q, want %q", tc.value, key, tc.key)
		}
		if fold != strings.ToLower(tc.value) {
			t.Errorf("search changed identity fold %q to %q", tc.value, fold)
		}
	}
}

func TestTrackSearchWordsSurviveUpdatesAndIndexRebuild(t *testing.T) {
	db := openScratch(t)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var mediaID, fileID string
	if err := db.QueryRow(`INSERT INTO media (title, media_type) VALUES ('Album', 'music') RETURNING id`).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO media_files (media_id, file_path, title, artist) VALUES ($1, 'test.flac', $2, $3) RETURNING id`, mediaID, "Gr\u00f6\u00dfe der Stra\u00dfe", "Bj\u00f6rk").Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	search := func(term string, want int) {
		t.Helper()
		predicate, args := TrackSearchPredicate("mf", 1, term)
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM media_files mf WHERE `+predicate, args...).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Errorf("search %q found %d, want %d", term, count, want)
		}
	}
	search("groesse strasse", 1)
	search("bjork strasse", 1)
	search("strasse unrelated", 0)
	search("%", 0)
	search("_", 0)
	if _, err := db.Exec(`UPDATE media_files SET title = $2, artist = NULL WHERE id = $1`, fileID, "Am\u00e9lie"); err != nil {
		t.Fatal(err)
	}
	search("groesse", 0)
	search("bjork", 0)
	search("Ame\u0301lie", 1)
	if SQLDialect().Name() == string(BackendSQLite) {
		if _, err := db.Exec(`DELETE FROM media_files_search WHERE media_files_search MATCH '"amelie"'`); err != nil {
			t.Fatal(err)
		}
		search("amelie", 0)
		if err := RunMigrations(db); err != nil {
			t.Fatal(err)
		}
		search("amelie", 1)
	}
	if _, err := db.Exec(`DELETE FROM media_files WHERE id = $1`, fileID); err != nil {
		t.Fatal(err)
	}
	search("amelie", 0)
}

func TestTrackSearchRebuildsAnUnnormalizedCache(t *testing.T) {
	db := openScratch(t)
	if SQLDialect().Name() != string(BackendSQLite) {
		t.Skip("the trigram cache is SQLite-only")
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media (title, media_type) VALUES ('Album', 'music');
INSERT INTO media_files (media_id, file_path, title) SELECT id, 'test.flac', 'Amélie' FROM media;
DROP TRIGGER media_files_search_ai;
DROP TRIGGER media_files_search_ad;
DROP TRIGGER media_files_search_au;
DROP TABLE media_files_search;
DROP VIEW media_files_search_source;
CREATE VIRTUAL TABLE media_files_search USING fts5(title, artist, content='media_files', tokenize='trigram');
INSERT INTO media_files_search(media_files_search) VALUES('rebuild');`); err != nil {
		t.Fatal(err)
	}
	predicate, args := TrackSearchPredicate("mf", 1, "amelie")
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_files mf WHERE `+predicate, args...).Scan(&count); err != nil || count != 0 {
		t.Fatalf("the raw cache unexpectedly matched: count=%d err=%v", count, err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_files mf WHERE `+predicate, args...).Scan(&count); err != nil || count != 1 {
		t.Fatalf("the rebuilt cache did not match: count=%d err=%v", count, err)
	}
	if _, err := db.Exec(`UPDATE media_files SET title = 'Renamed'`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_files mf WHERE `+predicate, args...).Scan(&count); err != nil || count != 0 {
		t.Fatalf("the rebuilt cache did not follow the update: count=%d err=%v", count, err)
	}
}
