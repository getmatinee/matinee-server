// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin user-activity statistics aggregated from play_events

package api

import (
	"database/sql"
	"net/http"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type userActivityRow struct {
	UserID         string             `json:"user_id"`
	Username       string             `json:"username"`
	FirstName      string             `json:"first_name"`
	AvatarURL      *string            `json:"avatar_url"`
	WatchedSeconds float64            `json:"watched_seconds"`
	PlayCount      int                `json:"play_count"`
	LastPlayedAt   *string            `json:"last_played_at"`
	TypeSeconds    map[string]float64 `json:"type_seconds"`
}

type topTitleRow struct {
	MediaID        string  `json:"media_id"`
	Title          string  `json:"title"`
	PosterURL      string  `json:"poster_url"`
	MediaType      string  `json:"media_type"`
	PlayCount      int     `json:"play_count"`
	WatchedSeconds float64 `json:"watched_seconds"`
	UniqueUsers    int     `json:"unique_users"`
}

func (s *Server) getUserActivityStats(c *gin.Context) {
	days := historyWindowDays(c)

	users, err := s.queryUserTotals(days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if err := s.mergeUserTypeMix(days, users); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	topMovies, err := s.queryTopTitles(days, mediatype.FilmTypes())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	topSeries, err := s.queryTopTitles(days, mediatype.SeriesTypes())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	totalSeconds, totalPlays, activeUsers := 0.0, 0, 0
	typeTotals := map[string]float64{}
	for _, u := range users {
		totalSeconds += u.WatchedSeconds
		totalPlays += u.PlayCount
		if u.WatchedSeconds > 0 {
			activeUsers++
		}
		for k, v := range u.TypeSeconds {
			typeTotals[k] += v
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"window_days":           days,
		"total_watched_seconds": totalSeconds,
		"total_plays":           totalPlays,
		"active_users":          activeUsers,
		"users":                 users,
		"top_movies":            topMovies,
		"top_series":            topSeries,
		"type_totals":           typeTotals,
	})
}

// Zero days means all time, which the queries gate on the days argument rather than on this cutoff
func activityCutoff(days int) time.Time {
	return time.Now().UTC().AddDate(0, 0, -days)
}

// Counts only sessions with 10 credited seconds or a completion, like queryTopTitles, so skipping tracks does not inflate them
func (s *Server) queryUserTotals(days int) ([]*userActivityRow, error) {
	rows, err := s.db.Query(`
		SELECT u.id, u.username, COALESCE(u.first_name, ''),
		       COALESCE(SUM(pe.watched_seconds), 0),
		       COUNT(pe.id) FILTER (WHERE pe.watched_seconds >= 10 OR pe.completed),
		       MAX(pe.last_heartbeat_at), u.avatar_file
		FROM users u
		LEFT JOIN play_events pe ON pe.user_id = u.id
		  AND ($1 = 0 OR pe.started_at > $2)
		GROUP BY u.id, u.username, u.first_name, u.avatar_file
		ORDER BY 4 DESC, u.username
	`, days, activityCutoff(days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := []*userActivityRow{}
	for rows.Next() {
		u := &userActivityRow{TypeSeconds: map[string]float64{}}
		var last *time.Time
		var avatarFile sql.NullString
		if err := rows.Scan(&u.UserID, &u.Username, &u.FirstName, &u.WatchedSeconds, &u.PlayCount, &last, &avatarFile); err != nil {
			return nil, err
		}
		u.AvatarURL = avatarURL(avatarFile)
		if last != nil {
			formatted := last.UTC().Format(time.RFC3339)
			u.LastPlayedAt = &formatted
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return users, nil
}

func (s *Server) mergeUserTypeMix(days int, users []*userActivityRow) error {
	rows, err := s.db.Query(`
		SELECT user_id, media_type, SUM(watched_seconds)
		FROM play_events
		WHERE ($1 = 0 OR started_at > $2)
		GROUP BY user_id, media_type
	`, days, activityCutoff(days))
	if err != nil {
		return err
	}
	defer rows.Close()

	byID := map[string]*userActivityRow{}
	for _, u := range users {
		byID[u.UserID] = u
	}
	for rows.Next() {
		var userID, mediaType string
		var seconds float64
		if err := rows.Scan(&userID, &mediaType, &seconds); err != nil {
			return err
		}
		if u, ok := byID[userID]; ok {
			u.TypeSeconds[mediaType] = seconds
		}
	}
	return rows.Err()
}

func (s *Server) queryTopTitles(days int, types []string) ([]topTitleRow, error) {
	rows, err := s.db.Query(`
		SELECT m.id, m.title, COALESCE(m.poster_url, ''), m.media_type,
		       COUNT(*) FILTER (WHERE pe.watched_seconds >= 10 OR pe.completed),
		       SUM(pe.watched_seconds),
		       COUNT(DISTINCT pe.user_id) FILTER (WHERE pe.watched_seconds >= 10 OR pe.completed)
		FROM play_events pe
		JOIN media m ON m.id = pe.media_id
		WHERE ($1 = 0 OR pe.started_at > $2)
		  AND m.media_type IN `+database.In(3, len(types))+`
		GROUP BY m.id, m.title, m.poster_url, m.media_type
		ORDER BY 6 DESC, m.title, m.id
		LIMIT 10
	`, database.Expand([]any{days, activityCutoff(days)}, types)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	titles := []topTitleRow{}
	for rows.Next() {
		var t topTitleRow
		if err := rows.Scan(&t.MediaID, &t.Title, &t.PosterURL, &t.MediaType, &t.PlayCount, &t.WatchedSeconds, &t.UniqueUsers); err != nil {
			return nil, err
		}
		titles = append(titles, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return titles, nil
}

func (s *Server) getUserActivityHistory(c *gin.Context) {
	targetID, err := uuid.Parse(c.Param("userId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	items, err := s.queryPlayHistory(targetID, historyWindowDays(c), historyLimit(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
