// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Play history sessionized from playback heartbeats, and the query behind the admin user activity endpoint

package api

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Heartbeats less than 5 minutes apart share a session, and callers pass at in UTC
func (s *Server) recordPlayEvent(userID, fileID uuid.UUID, mediaType string, position float64, completed bool, at time.Time) {
	if mediaType == "" {
		return
	}
	s.playEvents.add(playEventKey{userID: userID, fileID: fileID}, mediaType, position, completed, at)
}

// The stored row decides extend or start, so a batched heartbeat follows the same rule as a single one
func applyPlayEvent(ctx context.Context, tx *sql.Tx, key playEventKey, entry *playEventPending) error {
	var openID uuid.UUID
	var lastHeartbeat time.Time
	var lastPosition float64
	// The row lock keeps two flushes arriving together from both crediting the same delta
	err := tx.QueryRowContext(ctx, `
		SELECT id, last_heartbeat_at, last_position_seconds
		FROM play_events
		WHERE user_id = $1 AND media_file_id = $2 AND last_heartbeat_at > $3
		ORDER BY last_heartbeat_at DESC
		LIMIT 1
		`+database.SQLDialect().LockRowClause(),
		key.userID, key.fileID, entry.at.Add(-5*time.Minute)).Scan(&openID, &lastHeartbeat, &lastPosition)

	switch err {
	case nil:
		// The step from the stored heartbeat to the first buffered one is what only this row knows
		credit := entry.credit + creditFor(entry.firstPos, lastPosition, entry.firstBeat, lastHeartbeat)
		if wall := entry.at.Sub(lastHeartbeat).Seconds() * 1.5; wall < credit {
			credit = max(wall, 0)
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE play_events SET
			    watched_seconds = watched_seconds + $2,
			    last_position_seconds = CASE WHEN $5 >= last_heartbeat_at THEN $3 ELSE last_position_seconds END,
			    max_position_seconds = GREATEST(max_position_seconds, $4),
			    last_heartbeat_at = GREATEST(last_heartbeat_at, $5),
			    completed = completed OR $6
			WHERE id = $1
		`, openID, credit, entry.position, entry.maxPos, entry.at, entry.completed)
	case sql.ErrNoRows:
		_, err = tx.ExecContext(ctx, `
			INSERT INTO play_events (user_id, media_id, media_file_id, media_type,
			    started_at, last_heartbeat_at, last_position_seconds, max_position_seconds, watched_seconds, completed)
			SELECT $1, mf.media_id, $2, $3, $4, $5, $6, $7, $8, $9
			FROM media_files mf
			WHERE mf.id = $2
		`, key.userID, key.fileID, entry.mediaType, entry.firstBeat, entry.at,
			entry.position, entry.maxPos, entry.credit, entry.completed)
	}
	return err
}

type playHistoryItem struct {
	ID              string  `json:"id"`
	StartedAt       string  `json:"started_at"`
	EndedAt         string  `json:"ended_at"`
	WatchedSeconds  float64 `json:"watched_seconds"`
	PositionSeconds float64 `json:"position_seconds"`
	Completed       bool    `json:"completed"`
	MediaType       string  `json:"media_type"`
	MediaID         string  `json:"media_id"`
	Title           string  `json:"title"`
	PosterURL       string  `json:"poster_url"`
	FileTitle       string  `json:"file_title"`
	DurationSeconds float64 `json:"duration_seconds"`
	SeasonNumber    *int    `json:"season_number,omitempty"`
	EpisodeNumber   *int    `json:"episode_number,omitempty"`
	EpisodeTitle    *string `json:"episode_title,omitempty"`
}

// Newest first, and days 0 means all time
func (s *Server) queryPlayHistory(userID uuid.UUID, days, limit int) ([]playHistoryItem, error) {
	rows, err := s.db.Query(`
		SELECT pe.id, pe.started_at, pe.last_heartbeat_at, pe.watched_seconds, pe.max_position_seconds,
		       pe.completed, pe.media_type, m.id, m.title, COALESCE(m.poster_url, ''),
		       COALESCE(mf.title, ''), COALESCE(mf.duration_seconds, 0),
		       `+episodeColumnSQL("pe.media_file_id", "ts.season_number")+`,
		       `+episodeColumnSQL("pe.media_file_id", "te.episode_number")+`,
		       `+episodeColumnSQL("pe.media_file_id", "te.title")+`
		FROM play_events pe
		JOIN media m ON m.id = pe.media_id
		LEFT JOIN media_files mf ON mf.id = pe.media_file_id
		WHERE pe.user_id = $1
		  AND ($2 = 0 OR pe.started_at > $3)
		ORDER BY pe.started_at DESC
		LIMIT $4
	`, userID, days, time.Now().UTC().AddDate(0, 0, -days), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []playHistoryItem{}
	for rows.Next() {
		var it playHistoryItem
		var started, ended time.Time
		if err := rows.Scan(&it.ID, &started, &ended, &it.WatchedSeconds, &it.PositionSeconds,
			&it.Completed, &it.MediaType, &it.MediaID, &it.Title, &it.PosterURL,
			&it.FileTitle, &it.DurationSeconds,
			&it.SeasonNumber, &it.EpisodeNumber, &it.EpisodeTitle); err != nil {
			return nil, err
		}
		it.StartedAt = started.UTC().Format(time.RFC3339)
		it.EndedAt = ended.UTC().Format(time.RFC3339)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func historyWindowDays(c *gin.Context) int {
	switch c.Query("days") {
	case "30":
		return 30
	case "0":
		return 0
	default:
		return 7
	}
}

func historyLimit(c *gin.Context) int {
	limit, err := strconv.Atoi(c.Query("limit"))
	if err != nil || limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}
