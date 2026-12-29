// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Buffers play-history heartbeats so a stream costs one write per flush, since SQLite serializes writers

package api

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// History is never read on a hot path, so a short lag costs nothing
const playEventFlushInterval = 10 * time.Second

type playEventKey struct {
	userID uuid.UUID
	fileID uuid.UUID
}

// credit leaves out the step from the stored row to the first buffered heartbeat, which only the flush can compute
type playEventPending struct {
	mediaType string
	credit    float64
	position  float64
	maxPos    float64
	completed bool
	at        time.Time
	firstBeat time.Time
	firstPos  float64
	lastBeat  time.Time
	lastPos   float64
}

type playEventBuffer struct {
	flushMu sync.Mutex
	mu      sync.Mutex
	pending map[playEventKey]*playEventPending
}

// Merges a failed flush back under newer heartbeats without losing their position or credit
func (b *playEventBuffer) restore(failed map[playEventKey]*playEventPending) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending == nil {
		b.pending = failed
		return
	}
	for key, older := range failed {
		newer := b.pending[key]
		if newer == nil {
			b.pending[key] = older
			continue
		}
		if older.at.After(newer.at) {
			older, newer = newer, older
		}
		newer.credit += older.credit + creditFor(newer.firstPos, older.lastPos, newer.firstBeat, older.lastBeat)
		newer.firstBeat, newer.firstPos = older.firstBeat, older.firstPos
		newer.maxPos = max(newer.maxPos, older.maxPos)
		newer.completed = newer.completed || older.completed
		b.pending[key] = newer
	}
}

func (b *playEventBuffer) add(key playEventKey, mediaType string, position float64, completed bool, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.pending == nil {
		b.pending = map[playEventKey]*playEventPending{}
	}
	entry := b.pending[key]
	if entry == nil {
		entry = &playEventPending{mediaType: mediaType, firstBeat: at, firstPos: position}
		b.pending[key] = entry
	} else {
		entry.credit += creditFor(position, entry.lastPos, at, entry.lastBeat)
	}
	entry.lastBeat = at
	entry.lastPos = position
	entry.position = position
	entry.maxPos = max(entry.maxPos, position)
	entry.at = at
	entry.completed = entry.completed || completed
	if mediaType != "" {
		entry.mediaType = mediaType
	}
}

func (b *playEventBuffer) drain() map[playEventKey]*playEventPending {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	out := b.pending
	b.pending = nil
	return out
}

// Clamped so a seek cannot inflate it and a paused keep-alive credits nothing
func creditFor(position, lastPosition float64, at, lastBeat time.Time) float64 {
	credit := position - lastPosition
	if credit < 0 {
		credit = 0
	}
	if wall := at.Sub(lastBeat).Seconds() * 1.5; wall < credit {
		credit = max(wall, 0)
	}
	return credit
}

// One transaction for every buffered session, with the extend-or-start rule still read from the stored row
func (s *Server) flushPlayEvents(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.playEvents.flushMu.Lock()
	defer s.playEvents.flushMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := s.playEvents.drain()
	if len(pending) == 0 {
		return nil
	}
	committed := false
	defer func() {
		if !committed {
			s.playEvents.restore(pending)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, entry := range pending {
		if err := applyPlayEvent(ctx, tx, key, entry); err != nil {
			s.logDebug("play history: failed to persist a session: %v", err)
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		s.logDebug("play history: failed to commit the buffered sessions: %v", err)
		return err
	}
	committed = true
	return nil
}
