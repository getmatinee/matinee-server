// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the maintenance sweep that merges case-collided genre and keyword rows and normalizes their spelling

package api

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

type vocabularySweepFixture struct {
	server  *Server
	db      *sql.DB
	mediaID [3]uuid.UUID
	exec    func(query string, args ...any)
}

func newVocabularySweepFixture(t *testing.T) *vocabularySweepFixture {
	t.Helper()
	db := dbtest.Open(t)
	libraryID := uuid.New()
	f := &vocabularySweepFixture{
		server:  &Server{db: db},
		db:      db,
		mediaID: [3]uuid.UUID{uuid.New(), uuid.New(), uuid.New()},
	}
	f.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'vocab-scratch', 'movie')`, libraryID)
	for i, id := range f.mediaID {
		f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, $3, 'movie')`,
			id, libraryID, "Vocab Scratch "+string(rune('A'+i)))
	}
	t.Cleanup(func() {
		for _, id := range f.mediaID {
			_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, id)
		}
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	return f
}

func (f *vocabularySweepFixture) seedGenre(t *testing.T, name string, media ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO genres (id, name) VALUES ($1, $2)`, id, name)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM genres WHERE id = $1`, id) })
	for _, mediaID := range media {
		f.exec(`INSERT INTO media_genres (media_id, genre_id) VALUES ($1, $2)`, mediaID, id)
	}
	return id
}

func (f *vocabularySweepFixture) seedKeyword(t *testing.T, name string, media ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO keywords (id, name) VALUES ($1, $2)`, id, name)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM keywords WHERE id = $1`, id) })
	for _, mediaID := range media {
		f.exec(`INSERT INTO media_keywords (media_id, keyword_id) VALUES ($1, $2)`, mediaID, id)
	}
	return id
}

func TestMaintenanceMergesCaseCollidedGenres(t *testing.T) {
	f := newVocabularySweepFixture(t)
	winnerID := f.seedGenre(t, "Rocksweep", f.mediaID[0], f.mediaID[1])
	loserID := f.seedGenre(t, "rocksweep", f.mediaID[1], f.mediaID[2])

	f.server.mergeDuplicateVocabulary()

	var name string
	if err := f.db.QueryRow(`SELECT name FROM genres WHERE id = $1`, winnerID).Scan(&name); err != nil {
		t.Fatalf("the canonically spelled row must survive the merge: %v", err)
	}
	if name != "Rocksweep" {
		t.Errorf("surviving row should keep its canonical spelling, got %q", name)
	}
	if err := f.db.QueryRow(`SELECT name FROM genres WHERE id = $1`, loserID).Scan(&name); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the case-collided duplicate row must be gone, got name %q err %v", name, err)
	}
	var links int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_genres WHERE genre_id = $1`, winnerID).Scan(&links); err != nil {
		t.Fatalf("counting winner links: %v", err)
	}
	if links != 3 {
		t.Errorf("winner must hold the union of both rows' links, want 3 got %d", links)
	}
	var orphaned int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_genres WHERE genre_id = $1`, loserID).Scan(&orphaned); err != nil {
		t.Fatalf("counting loser links: %v", err)
	}
	if orphaned != 0 {
		t.Errorf("no link may keep pointing at the merged-away row, got %d", orphaned)
	}
}

func TestMaintenanceRenamesNonNormalizedGenre(t *testing.T) {
	f := newVocabularySweepFixture(t)
	id := f.seedGenre(t, "electronicasweep &amp;", f.mediaID[0])

	f.server.mergeDuplicateVocabulary()

	var name string
	if err := f.db.QueryRow(`SELECT name FROM genres WHERE id = $1`, id).Scan(&name); err != nil {
		t.Fatalf("the renamed row must keep its id: %v", err)
	}
	if name != "Electronicasweep" {
		t.Errorf("stored name must become the normalized spelling, want %q got %q", "Electronicasweep", name)
	}
}

func TestMaintenanceDefersRenameWhenTargetNameTaken(t *testing.T) {
	f := newVocabularySweepFixture(t)
	takenID := f.seedGenre(t, "Duosweep", f.mediaID[0])
	blockedID := f.seedGenre(t, "duosweep &amp;", f.mediaID[1])

	f.server.mergeDuplicateVocabulary()

	var name string
	if err := f.db.QueryRow(`SELECT name FROM genres WHERE id = $1`, blockedID).Scan(&name); err != nil {
		t.Fatalf("the blocked row must stay put: %v", err)
	}
	if name != "duosweep &amp;" {
		t.Errorf("a rename whose target name is taken must wait for the next run, got %q", name)
	}
	if err := f.db.QueryRow(`SELECT name FROM genres WHERE id = $1`, takenID).Scan(&name); err != nil || name != "Duosweep" {
		t.Errorf("the row holding the target name must be untouched, got %q err %v", name, err)
	}
}

func TestMaintenanceMergesCaseCollidedKeywords(t *testing.T) {
	f := newVocabularySweepFixture(t)
	winnerID := f.seedKeyword(t, "Heistsweep", f.mediaID[0], f.mediaID[1])
	loserID := f.seedKeyword(t, "heistsweep", f.mediaID[1])

	f.server.mergeDuplicateVocabulary()

	var links int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_keywords WHERE keyword_id = $1`, winnerID).Scan(&links); err != nil {
		t.Fatalf("counting winner links: %v", err)
	}
	if links != 2 {
		t.Errorf("winner must hold the union of both rows' links, want 2 got %d", links)
	}
	var name string
	if err := f.db.QueryRow(`SELECT name FROM keywords WHERE id = $1`, loserID).Scan(&name); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the case-collided keyword row must be gone, got name %q err %v", name, err)
	}
}
