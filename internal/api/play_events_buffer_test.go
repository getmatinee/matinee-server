// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that buffering play history changes how often it is written and never what it records

package api

import (
	"context"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
)

type historyRow struct {
	watched   float64
	position  float64
	maxPos    float64
	completed int
	sessions  int
}

func TestFailedHistoryFlushRetainsCreditAndLatestPosition(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	at := time.Now().UTC().Add(-time.Minute)
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 100, false, at)
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 110, false, at.Add(10*time.Second))
	allowWrites := dbtest.FailWrites(t, f.db, "play_events", "INSERT")
	if err := f.server.flushPlayEvents(context.Background()); err == nil {
		t.Fatal("injected write failure was ignored")
	}
	allowWrites()
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 120, true, at.Add(20*time.Second))
	if err := f.server.flushPlayEvents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if row := f.history(t); row != (historyRow{watched: 20, position: 120, maxPos: 120, completed: 1, sessions: 1}) {
		t.Fatalf("history after retry = %+v", row)
	}
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 110, false, at.Add(10*time.Second))
	if err := f.server.flushPlayEvents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if row := f.history(t); row.watched != 20 || row.position != 120 || row.sessions != 1 {
		t.Fatalf("older replay changed history: %+v", row)
	}
}

func TestFailedHistoryBatchMergesConcurrentHeartbeats(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	at := time.Now().UTC().Add(-time.Minute)
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 100, false, at)
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 110, false, at.Add(10*time.Second))
	pending := f.server.playEvents.drain()
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 120, false, at.Add(20*time.Second))
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 130, true, at.Add(30*time.Second))
	f.server.playEvents.restore(pending)
	if err := f.server.flushPlayEvents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if row := f.history(t); row != (historyRow{watched: 30, position: 130, maxPos: 130, completed: 1, sessions: 1}) {
		t.Fatalf("history after overlapping flush = %+v", row)
	}
}

func (f *playbackFixture) history(t *testing.T) historyRow {
	t.Helper()
	var row historyRow
	if err := f.db.QueryRow(`
		SELECT COUNT(*), COALESCE(SUM(watched_seconds), 0), COALESCE(MAX(last_position_seconds), 0),
		       COALESCE(MAX(max_position_seconds), 0),
		       COALESCE(MAX(CASE WHEN completed THEN 1 ELSE 0 END), 0)
		FROM play_events WHERE user_id = $1 AND media_file_id = $2
	`, f.userID, f.fileID).Scan(&row.sessions, &row.watched, &row.position, &row.maxPos, &row.completed); err != nil {
		t.Fatalf("read history: %v", err)
	}
	return row
}

// Later flushes also pick the session up where the stored row left it
func TestBufferedHeartbeatsCreditWhatSingleOnesWould(t *testing.T) {
	start := time.Now().UTC().Add(-time.Minute)
	beats := []struct {
		offset   time.Duration
		position float64
	}{
		{0, 100}, {10 * time.Second, 110}, {20 * time.Second, 120},
		{30 * time.Second, 130}, {40 * time.Second, 140},
	}

	for _, tc := range []struct {
		name       string
		flushAfter map[int]bool
	}{
		{"one flush per heartbeat", map[int]bool{0: true, 1: true, 2: true, 3: true, 4: true}},
		{"two flushed windows", map[int]bool{2: true, 4: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "audiobook")
			for i, beat := range beats {
				f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", beat.position, false, start.Add(beat.offset))
				if tc.flushAfter[i] {
					_ = f.server.flushPlayEvents(context.Background())
				}
			}
			row := f.history(t)
			if row.sessions != 1 {
				t.Fatalf("stored %d sessions, want 1", row.sessions)
			}
			// Four steps of ten seconds each, none of them clamped
			if row.watched != 40 {
				t.Errorf("watched_seconds = %v, want 40", row.watched)
			}
			if row.position != 140 || row.maxPos != 140 {
				t.Errorf("stored position %v max %v, want 140 and 140", row.position, row.maxPos)
			}
		})
	}
}

func TestBufferedSeeksAndPausesCreditNoMoreThanWallTime(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	start := time.Now().UTC().Add(-time.Minute)

	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 100, false, start)
	// Jumping 500 seconds two seconds later may credit 3 at most
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 600, false, start.Add(2*time.Second))
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 600, false, start.Add(12*time.Second))
	f.server.recordPlayEvent(f.userID, f.fileID, "audiobook", 600, true, start.Add(22*time.Second))
	_ = f.server.flushPlayEvents(context.Background())

	row := f.history(t)
	if row.watched != 3 {
		t.Errorf("watched_seconds = %v, want 3", row.watched)
	}
	if row.completed != 1 {
		t.Error("the completed flag did not survive the flush")
	}
}
