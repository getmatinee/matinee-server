// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Reserves account capacity while a stream starts, transfers data or awaits its first heartbeat

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const streamStartGrace = 30 * time.Second

var errStreamLimit = errors.New("stream limit reached")

type streamReservation struct {
	title    uuid.UUID
	requests int
	until    time.Time
	ended    bool
}

type streamAdmissions struct {
	mu    sync.Mutex
	users map[uuid.UUID]*accountStreams
}

type accountStreams struct {
	mu         sync.Mutex
	files      map[uuid.UUID]*streamReservation
	references int
	used       time.Time
}

// Counts distinct titles across active playback reports and pending or transferring requests
func (s *Server) reserveStream(ctx context.Context, userID, fileID uuid.UUID, limit int) (func(bool), error) {
	admissions := &s.streamAdmissions
	admissions.mu.Lock()
	now := time.Now()
	for user, account := range admissions.users {
		if account.references == 0 && now.Sub(account.used) >= streamStartGrace {
			delete(admissions.users, user)
		}
	}
	if admissions.users == nil {
		admissions.users = map[uuid.UUID]*accountStreams{}
	}
	a := admissions.users[userID]
	if a == nil {
		a = &accountStreams{files: map[uuid.UUID]*streamReservation{}}
		admissions.users[userID] = a
	}
	a.references++
	admissions.mu.Unlock()
	releaseAccount := func() {
		admissions.mu.Lock()
		a.references--
		a.used = time.Now()
		admissions.mu.Unlock()
	}
	reserved := false
	defer func() {
		if !reserved {
			releaseAccount()
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now = time.Now()
	for key, entry := range a.files {
		if entry.requests == 0 && !now.Before(entry.until) {
			delete(a.files, key)
		}
	}
	key := fileID
	entry := a.files[key]
	if entry == nil {
		queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var title uuid.UUID
		// An extra counts against its title's slot, like another part of it
		if err := s.db.QueryRowContext(queryCtx, `SELECT media_id FROM playable_files WHERE id = $1`, fileID).Scan(&title); err != nil {
			return nil, err
		}
		titles := map[uuid.UUID]bool{}
		for _, other := range a.files {
			titles[other.title] = true
		}
		reservedTitle := titles[title]
		rows, err := s.db.QueryContext(queryCtx, s.activeTitlesQuery(), userID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var activeTitle uuid.UUID
			if err := rows.Scan(&activeTitle); err != nil {
				return nil, err
			}
			titles[activeTitle] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		delete(titles, title)
		if !reservedTitle && len(titles) >= limit {
			return nil, errStreamLimit
		}
		entry = &streamReservation{title: title}
		a.files[key] = entry
	}
	entry.requests++
	entry.ended = false
	reserved = true
	return func(success bool) {
		defer releaseAccount()
		a.mu.Lock()
		defer a.mu.Unlock()
		entry.requests--
		if success && !entry.ended {
			entry.until = time.Now().Add(streamStartGrace)
		}
		if entry.requests == 0 && !time.Now().Before(entry.until) {
			delete(a.files, key)
		}
	}, nil
}

// Returns a deferred completion callback, or nil after writing an admission error
func (s *Server) beginStreamRequest(c *gin.Context, userID, fileID string) func() {
	limit := s.currentServerSettings().MaxConcurrentStreams
	if limit <= 0 {
		return func() {}
	}
	user, userErr := uuid.Parse(userID)
	file, fileErr := uuid.Parse(fileID)
	if userErr != nil || fileErr != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Invalid stream identity"})
		return nil
	}
	finish, err := s.reserveStream(c.Request.Context(), user, file, limit)
	if err != nil {
		c.Header("Cache-Control", "no-store")
		if errors.Is(err, errStreamLimit) {
			jsonError(c, http.StatusTooManyRequests, ErrStreamLimitReached, fmt.Sprintf("Stream limit reached. At most %d streams may play at once", limit), gin.H{"limit": limit})
		} else if errors.Is(err, sql.ErrNoRows) {
			respondMediaFileError(c, errMediaFileMissing)
		} else {
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check stream capacity"})
		}
		return nil
	}
	return func() { finish(c.Writer.Status() < http.StatusBadRequest && c.Request.Context().Err() == nil) }
}

func (s *Server) renewStreamAdmission(userID, fileID uuid.UUID) {
	admissions := &s.streamAdmissions
	admissions.mu.Lock()
	account := admissions.users[userID]
	if account == nil {
		admissions.mu.Unlock()
		return
	}
	account.references++
	admissions.mu.Unlock()
	account.mu.Lock()
	now := time.Now()
	renewed := false
	if entry := account.files[fileID]; entry != nil && !entry.ended && (entry.requests > 0 || now.Before(entry.until)) {
		entry.until = now.Add(streamStartGrace)
		renewed = true
	}
	account.mu.Unlock()
	admissions.mu.Lock()
	account.references--
	if renewed {
		account.used = now
	}
	admissions.mu.Unlock()
}

func (s *Server) releaseStreamAdmission(userID, fileID uuid.UUID) {
	admissions := &s.streamAdmissions
	admissions.mu.Lock()
	account := admissions.users[userID]
	if account == nil {
		admissions.mu.Unlock()
		return
	}
	account.references++
	admissions.mu.Unlock()
	account.mu.Lock()
	if entry := account.files[fileID]; entry != nil {
		entry.ended = true
		entry.until = time.Time{}
		if entry.requests == 0 {
			delete(account.files, fileID)
		}
	}
	account.mu.Unlock()
	admissions.mu.Lock()
	account.references--
	account.used = time.Now()
	admissions.mu.Unlock()
}

// The titles the account at $1 is playing right now, read through the index on account and update time
func (s *Server) activeTitlesQuery() string {
	return `
		SELECT DISTINCT mf.media_id FROM playback_state ps
		JOIN media_files mf ON mf.id = ps.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE ps.user_id = $1 AND ` + s.activePlaybackPredicate()
}
