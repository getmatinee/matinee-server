// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the cast sweep selection, its refusal without a TMDB key, the inherited cast flag and the published progress

package api

import (
	"context"
	"database/sql"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/google/uuid"
)

type castFixture struct {
	server    *Server
	db        *sql.DB
	libraryID uuid.UUID
	exec      func(query string, args ...any)
}

func newCastFixture(t *testing.T, tmdbKey string) *castFixture {
	t.Helper()
	db := dbtest.Open(t)
	server := &Server{db: db, background: context.Background()}
	server.metadataSettings.set(models.MetadataSettings{
		Providers:        models.MetadataProviderKeys{TMDBAPIKey: tmdbKey},
		ProviderPriority: []string{"local", "tmdb"},
	})
	server.jobsSettings.set(defaultJobsSettings())

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	libraryID := uuid.New()
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'cast-scratch', 'movie')`, libraryID)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM media WHERE library_id = $1`, libraryID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	f := &castFixture{server: server, db: db, exec: exec}
	f.libraryID = libraryID
	return f
}

func (f *castFixture) insertMovie(t *testing.T, title string, tmdbID *int) uuid.UUID {
	t.Helper()
	mediaID := uuid.New()
	f.exec(`
		INSERT INTO media (id, library_id, title, media_type, tmdb_id)
		VALUES ($1, $2, $3, 'movie', $4)
	`, mediaID, f.libraryID, title, tmdbID)
	return mediaID
}

func (f *castFixture) pending(t *testing.T, mediaID uuid.UUID, manual bool) bool {
	t.Helper()
	rows, err := f.db.Query(castPendingSQL(defaultJobsSettings().CastSyncRetryHours, manual, f.server.onlineTrailers()))
	if err != nil {
		t.Fatalf("pending query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var mediaType string
		var tmdbID int64
		var libraryID sql.NullString
		if err := rows.Scan(&id, &mediaType, &tmdbID, &libraryID); err != nil {
			t.Fatalf("scan pending: %v", err)
		}
		if id == mediaID {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pending rows: %v", err)
	}
	return false
}

func (f *castFixture) syncState(t *testing.T, mediaID uuid.UUID) (sql.NullTime, sql.NullString) {
	t.Helper()
	var syncedAt sql.NullTime
	var syncErr sql.NullString
	if err := f.db.QueryRow(`SELECT cast_synced_at, cast_sync_error FROM media WHERE id = $1`, mediaID).
		Scan(&syncedAt, &syncErr); err != nil {
		t.Fatalf("read cast sync state: %v", err)
	}
	return syncedAt, syncErr
}

// Without a key every item would fail, and stamping those would put the whole catalogue into backoff
func TestCastSweepWithoutTMDBKeyStampsNothing(t *testing.T) {
	f := newCastFixture(t, "")
	tmdbID := 603
	mediaID := f.insertMovie(t, "The Matrix", &tmdbID)

	if !f.pending(t, mediaID, false) {
		t.Fatal("a never-synced movie with a tmdb id must be pending")
	}
	if processed := f.server.sweepMissingCast(false); processed != 0 {
		t.Errorf("sweep processed %d items without a TMDB key, want 0", processed)
	}
	syncedAt, syncErr := f.syncState(t, mediaID)
	if syncedAt.Valid || syncErr.Valid {
		t.Errorf("sweep stamped cast_synced_at=%v cast_sync_error=%v, want both untouched", syncedAt, syncErr)
	}
	if !f.pending(t, mediaID, false) {
		t.Error("the movie must still be pending after a keyless sweep")
	}
}

func TestCastPendingSelection(t *testing.T) {
	f := newCastFixture(t, "key")
	tmdbID := 603

	fresh := f.insertMovie(t, "Fresh Failure", &tmdbID)
	f.exec(`UPDATE media SET cast_sync_error = 'boom', cast_synced_at = NOW() WHERE id = $1`, fresh)
	stale := f.insertMovie(t, "Stale Failure", &tmdbID)
	f.exec(`UPDATE media SET cast_sync_error = 'boom', cast_synced_at = NOW() - INTERVAL '8 days' WHERE id = $1`, stale)
	done := f.insertMovie(t, "Already Synced", &tmdbID)
	f.exec(`UPDATE media SET cast_synced_at = NOW(), trailers = '{}' WHERE id = $1`, done)
	unasked := f.insertMovie(t, "Synced With Trailers Off", &tmdbID)
	f.exec(`UPDATE media SET cast_synced_at = NOW() WHERE id = $1`, unasked)
	unmatched := f.insertMovie(t, "No Match", nil)
	locked := f.insertMovie(t, "Locked By Hand", &tmdbID)
	f.exec(`UPDATE media SET metadata_locked = TRUE, trailers = '{}' WHERE id = $1`, locked)
	lockedUnasked := f.insertMovie(t, "Locked Without Trailer", &tmdbID)
	f.exec(`UPDATE media SET metadata_locked = TRUE WHERE id = $1`, lockedUnasked)
	lockedFailure := f.insertMovie(t, "Locked Fresh Failure", &tmdbID)
	f.exec(`UPDATE media SET metadata_locked = TRUE, cast_sync_error = 'boom', cast_synced_at = NOW() WHERE id = $1`, lockedFailure)

	cases := []struct {
		name      string
		mediaID   uuid.UUID
		scheduled bool
		manual    bool
	}{
		{name: "a failure inside its retry window waits for the schedule", mediaID: fresh, scheduled: false, manual: true},
		{name: "a failure past its retry window comes back on its own", mediaID: stale, scheduled: true, manual: true},
		{name: "a synced item is never picked up again", mediaID: done, scheduled: false, manual: false},
		{name: "a synced item never asked for a trailer is asked", mediaID: unasked, scheduled: true, manual: true},
		{name: "an item without a tmdb id can never be swept", mediaID: unmatched, scheduled: false, manual: false},
		{name: "a locked item is left to its owner", mediaID: locked, scheduled: false, manual: false},
		{name: "a locked item never asked for a trailer is asked", mediaID: lockedUnasked, scheduled: true, manual: true},
		{name: "a locked failure waits out its retry window too", mediaID: lockedFailure, scheduled: false, manual: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.pending(t, tc.mediaID, false); got != tc.scheduled {
				t.Errorf("scheduled sweep selects it = %v, want %v", got, tc.scheduled)
			}
			if got := f.pending(t, tc.mediaID, true); got != tc.manual {
				t.Errorf("manual sync selects it = %v, want %v", got, tc.manual)
			}
		})
	}
}

// One title TMDB refuses once ended a run with thousands of titles left, which then waited half a day for the next one
func TestAFewFailuresDoNotEndTheCastRun(t *testing.T) {
	for processed, want := range map[int]bool{castSweepBatch: true, castSweepBatch - 1: true, castSweepBatch / 2: true, castSweepBatch/2 - 1: false, 0: false} {
		if got := castSweepContinues(processed); got != want {
			t.Errorf("after a pass of %d synced titles the run continues = %v, want %v", processed, got, want)
		}
	}
}

// Changed identity means the stored actors belong to the wrong title
func TestInvalidateCastSyncMakesTitlePendingAgain(t *testing.T) {
	f := newCastFixture(t, "key")
	tmdbID := 603
	mediaID := f.insertMovie(t, "Re-identified", &tmdbID)
	f.exec(`UPDATE media SET cast_synced_at = NOW(), cast_sync_error = 'boom' WHERE id = $1`, mediaID)

	if f.pending(t, mediaID, false) {
		t.Fatal("a freshly failed item must not be pending for the scheduled sweep yet")
	}
	apply := metadata.ApplyContext{Context: t.Context(), DB: f.db, NewIdentity: true}
	if err := apply.ApplyMovieDetails(mediaID, "movie.mkv", &metadata.MovieDetails{TitleDetails: metadata.TitleDetails{Title: "Correct movie", ID: "123"}}, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if !f.pending(t, mediaID, false) {
		t.Error("a re-identified title must be pending again")
	}
	if _, syncErr := f.syncState(t, mediaID); syncErr.Valid {
		t.Errorf("cast_sync_error = %q, want it cleared", syncErr.String)
	}
}

// Credit-less actors inflate the people count in the settings panel until maintenance collects them
func TestMaintenanceRemovesActorsWithoutCredits(t *testing.T) {
	f := newCastFixture(t, "key")
	tmdbID := 603
	mediaID := f.insertMovie(t, "Credited", &tmdbID)

	var creditedID, orphanID uuid.UUID
	if err := f.db.QueryRow(`
		INSERT INTO people (tmdb_person_id, name) VALUES (900001, 'Credited Actor') RETURNING id
	`).Scan(&creditedID); err != nil {
		t.Fatalf("insert credited actor: %v", err)
	}
	if err := f.db.QueryRow(`
		INSERT INTO people (tmdb_person_id, name) VALUES (900002, 'Forgotten Actor') RETURNING id
	`).Scan(&orphanID); err != nil {
		t.Fatalf("insert orphan actor: %v", err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM people WHERE tmdb_person_id IN (900001, 900002)`) })
	f.exec(`INSERT INTO media_cast (media_id, person_id) VALUES ($1, $2)`, mediaID, creditedID)

	f.server.cleanupOrphanedPeople()

	var creditedLeft, orphanLeft bool
	if err := f.db.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM people WHERE id = $1), EXISTS (SELECT 1 FROM people WHERE id = $2)
	`, creditedID, orphanID).Scan(&creditedLeft, &orphanLeft); err != nil {
		t.Fatalf("read people: %v", err)
	}
	if !creditedLeft {
		t.Error("an actor with a credit must survive maintenance")
	}
	if orphanLeft {
		t.Error("an actor without any credit must be collected")
	}
}

// Cast settings read a running sweep's counts off the jobs feed, so the schedule carries them only while it runs
func TestRunningCastSweepPublishesItsCountsOnTheSchedule(t *testing.T) {
	f := newCastFixture(t, "key")
	f.server.plugins = &plugins.Manager{}
	tmdbID := 42
	f.insertMovie(t, "Pending", &tmdbID)
	f.insertMovie(t, "No id", nil)

	castOf := func() jobSchedule {
		t.Helper()
		for _, schedule := range f.server.jobSchedulesPayload()["schedules"].([]jobSchedule) {
			if schedule.ID == "cast_sync" {
				return schedule
			}
		}
		t.Fatal("no cast_sync schedule")
		return jobSchedule{}
	}

	castSyncing.Store(true)
	t.Cleanup(func() { castSyncing.Store(false) })
	running := castOf()
	for key, want := range map[string]int{"media_pending": 1, "pending_new": 1, "failed": 0, "people": 0, "media_with_cast": 0} {
		if got, ok := running.Extra[key].(int); !ok || got != want {
			t.Errorf("extra[%q] = %v, want %d", key, running.Extra[key], want)
		}
	}

	castSyncing.Store(false)
	if idle := castOf(); idle.Extra != nil {
		t.Errorf("an idle sweep still publishes %v", idle.Extra)
	}
}
