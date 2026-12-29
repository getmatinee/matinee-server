// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the certification backfill leaves a locked item alone, when it picks work and when it writes

package api

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
)

func certificationPending(t *testing.T, f *castFixture, mediaID uuid.UUID) bool {
	t.Helper()
	rows, err := f.db.Query(certificationPendingSQL)
	if err != nil {
		t.Fatalf("pending query: %v", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var id uuid.UUID
		var mediaType string
		var tmdbID int64
		var libraryID sql.NullString
		if err := rows.Scan(&id, &mediaType, &tmdbID, &libraryID); err != nil {
			t.Fatalf("scan pending: %v", err)
		}
		if id == mediaID {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pending rows: %v", err)
	}
	return found
}

func TestCertificationSweepSkipsLockedItems(t *testing.T) {
	f := newCastFixture(t, "key")
	tmdbID := 603
	open := f.insertMovie(t, "Open For Enrichment", &tmdbID)
	locked := f.insertMovie(t, "Locked By Hand", &tmdbID)
	f.exec(`UPDATE media SET metadata_locked = TRUE WHERE id = $1`, locked)

	if !certificationPending(t, f, open) {
		t.Error("an unlocked item without a certification must be pending")
	}
	if certificationPending(t, f, locked) {
		t.Error("a locked item must stay out of the certification sweep")
	}
}

// Clearing a locked item's certification is a decision the next sweep may not undo
func TestCertificationWriteLeavesALockedItemAlone(t *testing.T) {
	f := newCastFixture(t, "key")
	tmdbID := 603
	locked := f.insertMovie(t, "Locked By Hand", &tmdbID)
	f.exec(`UPDATE media SET metadata_locked = TRUE, certification = '', certification_age = NULL WHERE id = $1`, locked)
	open := f.insertMovie(t, "Open For Enrichment", &tmdbID)

	for _, mediaID := range []uuid.UUID{locked, open} {
		if _, err := f.db.Exec(certificationWriteSQL, mediaID, "FSK 16", 16); err != nil {
			t.Fatalf("certification write: %v", err)
		}
	}
	var lockedLabel, openLabel sql.NullString
	if err := f.db.QueryRow(`SELECT certification FROM media WHERE id = $1`, locked).Scan(&lockedLabel); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(`SELECT certification FROM media WHERE id = $1`, open).Scan(&openLabel); err != nil {
		t.Fatal(err)
	}
	if lockedLabel.String != "" {
		t.Errorf("the locked item was stamped with %q", lockedLabel.String)
	}
	if openLabel.String != "FSK 16" {
		t.Errorf("an unlocked item was left at %q, want the fetched certification", openLabel.String)
	}
}
