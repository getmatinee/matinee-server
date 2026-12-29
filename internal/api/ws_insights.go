// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Live "active streams" feed for the admin server-insights panel

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const activeStreamsWindow = models.ActiveStreamsWindow

// ps is the playback row and m the media row. Paused rows stop counting past the per-type pause limit, 0 meaning never
func (s *Server) activePlaybackPredicate() string {
	settings := s.currentServerSettings()
	cutoff := func(minutes int) string {
		if minutes <= 0 {
			return "TRUE"
		}
		return fmt.Sprintf("ps.paused_since > NOW() - INTERVAL '%d minutes'", minutes)
	}
	return fmt.Sprintf(
		"(ps.updated_at > NOW() - INTERVAL '%[1]s' AND ps.updated_at <= NOW()"+
			" AND (NOT ps.paused OR ps.paused_since IS NULL"+
			" OR CASE WHEN m.media_type IN %[2]s THEN %[3]s ELSE %[4]s END))",
		activeStreamsWindow, mediatype.AudioSQL,
		cutoff(settings.MaxPauseMinutesAudio), cutoff(settings.MaxPauseMinutesVideo))
}

// The same line the streaming services draw. Below it a music report moves nothing but the playhead
const musicPlayMinimum = 30

// Tracks this long are mixes or live sets worth resuming, and shorter music always starts from the beginning
const musicResumeMinimumDuration = 15 * 60

// Not the stored playhead. A missing row stays missing, so a caller can tell a file nobody played from one at its start
func (s *Server) resumePositionExpr(ps, m, mf string) string {
	return fmt.Sprintf(
		"CASE WHEN %[1]s.current_time_seconds IS NULL OR %[2]s.media_type = 'audiobook'"+
			" THEN %[1]s.current_time_seconds"+
			" WHEN %[1]s.current_time_seconds < %[3]d THEN 0"+
			" WHEN %[2]s.media_type = 'music' AND COALESCE(%[4]s.duration_seconds, 0) < %[5]d THEN 0"+
			" ELSE %[1]s.current_time_seconds END",
		ps, m, s.currentServerSettings().MinResumeSeconds, mf, musicResumeMinimumDuration)
}

// Unreadable counts show as nobody playing, which only the display relies on
func (s *Server) countActiveStreams() int {
	var count int
	_ = s.db.QueryRowContext(s.bgCtx(), `
		SELECT COUNT(*)
		FROM playback_state ps
		JOIN media_files mf ON mf.id = ps.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE `+s.activePlaybackPredicate()).Scan(&count)
	return count
}

// The files of the video playbacks, which a background full-file decode competes with for CPU and disk
func (s *Server) activeVideoFiles() (map[uuid.UUID]bool, error) {
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT DISTINCT ps.media_file_id
		FROM playback_state ps
		JOIN media_files mf ON mf.id = ps.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE `+s.activePlaybackPredicate()+` AND m.media_type IN `+mediatype.VisualSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[uuid.UUID]bool{}
	for rows.Next() {
		var fileID uuid.UUID
		if err := rows.Scan(&fileID); err != nil {
			return nil, err
		}
		files[fileID] = true
	}
	return files, rows.Err()
}

var insights = newWSHub(8)

var (
	insightsLastMu    sync.Mutex
	insightsLastCount = -1
)

func insightsFrame(count int) []byte {
	msg, _ := json.Marshal(gin.H{"type": "insights", "active_streams": count})
	return msg
}

func (s *Server) statsFrame(ctx context.Context) []byte {
	nowPlaying, err := s.collectNowPlaying()
	if err != nil {
		nowPlaying = gin.H{"entries": []any{}, "active_sessions": 0}
	}
	msg, _ := json.Marshal(gin.H{
		"type":        "stats",
		"server":      s.collectServerStats(),
		"now_playing": nowPlaying,
		"bandwidth":   s.collectBandwidth(60),
		"gpu":         s.collectGPUStats(ctx),
	})
	return msg
}

func (s *Server) startInsightsBroadcaster() {
	statsTick := 0
	s.startPeriodicWorker(3*time.Second, 3*time.Second, func() {
		if insights.empty() {
			insightsLastMu.Lock()
			insightsLastCount = -1
			insightsLastMu.Unlock()
			return
		}
		count := s.countActiveStreams()
		insightsLastMu.Lock()
		changed := count != insightsLastCount
		insightsLastCount = count
		insightsLastMu.Unlock()
		if changed {
			insights.publish(insightsFrame(count))
		}
		statsTick++
		if statsTick%2 == 0 {
			insights.publish(s.statsFrame(s.bgCtx()))
		}
	})
}

func (s *Server) wsInsights(c *gin.Context) {
	conn, ok := s.upgradeAdminWS(c)
	if !ok {
		return
	}
	defer conn.Close()

	if !wsWrite(conn, websocket.TextMessage, insightsFrame(s.countActiveStreams())) {
		return
	}
	if !wsWrite(conn, websocket.TextMessage, s.statsFrame(c.Request.Context())) {
		return
	}

	sub := insights.subscribe()
	defer insights.unsubscribe(sub)

	wsPump(conn, sub, func(payload []byte) ([]byte, bool) {
		return payload, true
	})
}
