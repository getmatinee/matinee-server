// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Durable administrative stops revoke stream tokens independently of later playback starts

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const streamTokenLifetime = 6 * time.Hour
const stoppedPlaybackGrace = time.Minute

type playbackStop struct {
	at      int64
	resumed bool
}

func stoppedPlaybackKey(userID, fileID string) string {
	return userID + "|" + fileID
}

// The query runs outside stoppedPlaybackMu, which every segment, playlist and direct-play request takes
func (s *Server) ensurePlaybackStops(ctx context.Context) error {
	s.stoppedPlaybackMu.Lock()
	loaded := s.stoppedPlayback != nil
	s.stoppedPlaybackMu.Unlock()
	if loaded {
		return nil
	}
	stops, err := s.loadPlaybackStops(ctx)
	if err != nil {
		return err
	}
	s.stoppedPlaybackMu.Lock()
	defer s.stoppedPlaybackMu.Unlock()
	// Loads that raced another are dropped rather than merged, since both read the same committed rows
	if s.stoppedPlayback == nil {
		s.stoppedPlayback = stops
	}
	return nil
}

// Failed reads leave the cache uninitialized, so the next request tries again
func (s *Server) loadPlaybackStops(ctx context.Context) (map[string]playbackStop, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, media_file_id, stopped_at, resumed FROM playback_stops WHERE stopped_at >= $1`, time.Now().Add(-streamTokenLifetime).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stops := make(map[string]playbackStop)
	for rows.Next() {
		var userID, fileID string
		var stop playbackStop
		if err := rows.Scan(&userID, &fileID, &stop.at, &stop.resumed); err != nil {
			return nil, err
		}
		stops[stoppedPlaybackKey(userID, fileID)] = stop
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return stops, nil
}

func (s *Server) playbackStop(ctx context.Context, userID, fileID string) (playbackStop, error) {
	if err := s.ensurePlaybackStops(ctx); err != nil {
		return playbackStop{}, err
	}
	s.stoppedPlaybackMu.Lock()
	defer s.stoppedPlaybackMu.Unlock()
	return s.stoppedPlayback[stoppedPlaybackKey(userID, fileID)], nil
}

func (stop playbackStop) active() bool {
	return stop.at > 0 && time.Now().Unix() <= stop.at+int64(streamTokenLifetime/time.Second)
}

// Resuming reports never removes the cutoff that rejects tokens from the stopped playback
func (s *Server) resumePlayback(ctx context.Context, userID, fileID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.ensurePlaybackStops(ctx); err != nil {
		return false, err
	}
	key := stoppedPlaybackKey(userID, fileID)
	s.stoppedPlaybackMu.Lock()
	stop := s.stoppedPlayback[key]
	s.stoppedPlaybackMu.Unlock()
	if !stop.active() {
		return true, nil
	}
	if time.Now().Unix() < stop.at+int64(stoppedPlaybackGrace/time.Second) {
		return false, nil
	}
	if !stop.resumed {
		// The cutoff has to match the one this resume read, or a stop written meanwhile is marked resumed
		if _, err := s.db.ExecContext(ctx, `UPDATE playback_stops SET resumed = TRUE WHERE user_id = $1 AND media_file_id = $2 AND stopped_at = $3`, userID, fileID, stop.at); err != nil {
			return false, err
		}
		s.stoppedPlaybackMu.Lock()
		// Stops recorded while this resume ran are a newer cutoff that nobody has resumed
		if current := s.stoppedPlayback[key]; current.at == stop.at {
			current.resumed = true
			s.stoppedPlayback[key] = current
		}
		s.stoppedPlaybackMu.Unlock()
	}
	return true, nil
}

func (s *Server) authorizePlaybackToken(c *gin.Context, claims *streamTokenClaims) bool {
	stop, err := s.playbackStop(c.Request.Context(), claims.UserID, claims.FileID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check playback state"})
		return false
	}
	if stop.active() && (claims.IssuedAt == nil || claims.IssuedAt.Unix() <= stop.at) {
		jsonError(c, http.StatusForbidden, ErrStoppedByAdmin, "Playback was stopped by an administrator")
		return false
	}
	return true
}

func (s *Server) stopPlayback(ctx context.Context, userID, fileID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.ensurePlaybackStops(ctx); err != nil {
		return err
	}
	key := stoppedPlaybackKey(userID.String(), fileID.String())
	s.stoppedPlaybackMu.Lock()
	at := max(time.Now().Unix(), s.stoppedPlayback[key].at)
	s.stoppedPlaybackMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE playback_state SET `+endedSessionColumns+` WHERE user_id = $1 AND media_file_id = $2`, userID, fileID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO playback_stops (user_id, media_file_id, stopped_at, resumed) VALUES ($1, $2, $3, FALSE)
        ON CONFLICT (user_id, media_file_id) DO UPDATE SET stopped_at = EXCLUDED.stopped_at, resumed = FALSE`, userID, fileID, at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playback_stops WHERE stopped_at < $1`, at-int64(streamTokenLifetime/time.Second)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.stoppedPlaybackMu.Lock()
	defer s.stoppedPlaybackMu.Unlock()
	for cached, stop := range s.stoppedPlayback {
		if !stop.active() {
			delete(s.stoppedPlayback, cached)
		}
	}
	// Never lower a cutoff another stop recorded meanwhile, or its tokens come back to life
	if current := s.stoppedPlayback[key]; current.at <= at {
		s.stoppedPlayback[key] = playbackStop{at: at}
	}
	return nil
}

// Ends one user's playback of one file. The client learns of it through the expired verdict on its next report
func (s *Server) stopPlaybackHandler(c *gin.Context) {
	var req struct {
		UserID      string `json:"user_id"`
		MediaFileID string `json:"media_file_id"`
	}
	if !bindJSON(c, &req) {
		return
	}
	userID, err := uuid.Parse(req.UserID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user_id"})
		return
	}
	fileID, err := uuid.Parse(req.MediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}
	if err := s.stopPlayback(c.Request.Context(), userID, fileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update playback state"})
		return
	}
	s.playback.forget(userID)
	s.releaseStreamAdmission(userID, fileID)
	removed := s.transcoder.RemoveUserFile(userID.String(), fileID.String())
	_ = s.flushPlayEvents(s.bgCtx())
	c.JSON(http.StatusOK, gin.H{"status": "stopped", "sessions": removed})
}
