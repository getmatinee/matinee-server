// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tells playback attempts on a file apart, so a delayed report cannot move the position of the attempt that replaced it

package api

import (
	"database/sql"
	"hash/fnv"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Only has to outlive reports still in flight from the replaced attempt
const attemptRetention = 30 * time.Minute

type playbackAttempts struct {
	mu      sync.Mutex
	current map[string]attemptRecord
	holds   [64]sync.Mutex
}

func (s *Server) streamPlaybackAttempt(c *gin.Context, userID, fileID, previous string) (string, bool) {
	if previous == "" {
		return s.registerPlaybackAttempt(userID, fileID), true
	}
	release := s.holdPlaybackAttempt(userID, fileID)
	defer release()
	fresh, reason := s.playbackAttemptState(userID, fileID, previous)
	if reason == "" && !fresh {
		user, userErr := uuid.Parse(userID)
		file, fileErr := uuid.Parse(fileID)
		if userErr != nil || fileErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid playback identity"})
			return "", false
		}
		var stopped bool
		err := s.db.QueryRowContext(c.Request.Context(), `SELECT stopped_at IS NOT NULL FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, user, file).Scan(&stopped)
		if err != nil && err != sql.ErrNoRows {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check playback state"})
			return "", false
		}
		_, mediaType := s.fileDurationAndType(file)
		if stopped {
			reason = "ended"
		} else if s.pauseExpired(user, file, mediaType) {
			reason = "paused"
		}
	}
	if reason != "" {
		c.JSON(http.StatusConflict, gin.H{"status": "expired", "reason": reason, "error": "Playback session ended"})
		return "", false
	}
	s.attempts.mu.Lock()
	if s.attempts.current == nil {
		s.attempts.current = map[string]attemptRecord{}
	}
	key := attemptKey(userID, fileID)
	record := s.attempts.current[key]
	record.id = previous
	record.seen = time.Now()
	s.attempts.current[key] = record
	s.attempts.mu.Unlock()
	return previous, true
}

type attemptRecord struct {
	id    string
	seen  time.Time
	fresh bool
	ended string
}

func attemptKey(userID, fileID string) string {
	return userID + "\x00" + fileID
}

// Keeps the decision a report makes and the write it guards together, and the returned release may run twice
func (s *Server) holdPlaybackAttempt(userID, fileID string) func() {
	lock := &s.attempts.holds[attemptShard(attemptKey(userID, fileID))]
	lock.Lock()
	var once sync.Once
	return func() { once.Do(lock.Unlock) }
}

func attemptShard(key string) int {
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(key))
	return int(sum.Sum32() % 64)
}

// The client sends this id back with every progress report, which exposes reports from an earlier attempt
func (s *Server) registerPlaybackAttempt(userID, fileID string) string {
	if userID == "" || fileID == "" {
		return ""
	}
	release := s.holdPlaybackAttempt(userID, fileID)
	defer release()
	id := uuid.NewString()
	now := time.Now()
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	if s.attempts.current == nil {
		s.attempts.current = map[string]attemptRecord{}
	}
	for key, record := range s.attempts.current {
		if now.Sub(record.seen) > attemptRetention {
			delete(s.attempts.current, key)
		}
	}
	s.attempts.current[attemptKey(userID, fileID)] = attemptRecord{id: id, seen: now, fresh: true}
	return id
}

func (s *Server) playbackAttemptState(userID, fileID, attempt string) (bool, string) {
	if attempt == "" {
		return false, ""
	}
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	record, known := s.attempts.current[attemptKey(userID, fileID)]
	if !known {
		if attemptNamesAnotherFile(s.attempts.current, attemptKey(userID, fileID), attempt) {
			return false, "superseded"
		}
		return false, ""
	}
	if record.id != attempt {
		return false, "superseded"
	}
	return record.fresh, record.ended
}

func (s *Server) recordPlaybackAttempt(userID, fileID, attempt, ended string) {
	if attempt == "" {
		return
	}
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	key := attemptKey(userID, fileID)
	record, known := s.attempts.current[key]
	if !known || record.id != attempt {
		return
	}
	record.fresh = false
	record.seen = time.Now()
	record.ended = ended
	s.attempts.current[key] = record
}

// Reports naming no attempt come from a client that predates attempts and are taken at face value
func (s *Server) attemptIsCurrent(userID, fileID, attempt string) bool {
	if attempt == "" {
		return true
	}
	key := attemptKey(userID, fileID)
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	record, known := s.attempts.current[key]
	if !known {
		return !attemptNamesAnotherFile(s.attempts.current, key, attempt)
	}
	if record.id != attempt {
		return false
	}
	record.seen = time.Now()
	s.attempts.current[attemptKey(userID, fileID)] = record
	return true
}

// Ids are unique, so a match under another key is a client reporting a position measured on the file it just left
func attemptNamesAnotherFile(current map[string]attemptRecord, key, attempt string) bool {
	for other, record := range current {
		if other != key && record.id == attempt {
			return true
		}
	}
	return false
}
