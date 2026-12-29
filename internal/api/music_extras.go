// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Track lyrics and recently played albums

package api

import (
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) getTrackLyrics(c *gin.Context) {
	fileID, err := uuid.Parse(c.Param("media_file_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}
	if !s.requestCanPlayMediaFile(c, fileID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Track not found"})
		return
	}
	var lyrics sql.NullString
	if err := s.db.QueryRow(`SELECT lyrics FROM media_files WHERE id = $1`, fileID).Scan(&lyrics); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Track not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"lyrics": lyrics.String})
}

// Without the bound every play state of the account is read to find a dozen albums
const recentMusicWindow = 365 * 24 * time.Hour

type recentMusicItem struct {
	models.Media
	LastPlayedAt time.Time `json:"last_played_at"`
}

func (s *Server) getRecentMusic(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	limit := 12
	if parsed, err := strconv.Atoi(c.DefaultQuery("limit", "12")); err == nil && parsed > 0 && parsed <= 50 {
		limit = parsed
	}

	accessFilter := " AND " + accessPredicate(c, defaultMediaCols, 1)

	rows, err := s.db.Query(`
		SELECT m.id, m.library_id, m.title, m.overview, m.release_date, m.poster_url, m.backdrop_url,
		       m.media_type, m.album_artist, m.metadata_locked, m.created_at, m.updated_at, MAX(ps.last_played_at)
		FROM playback_state ps
		JOIN media_files mf ON ps.media_file_id = mf.id
		JOIN media m ON mf.media_id = m.id
		WHERE ps.user_id = $1 AND ps.last_played_at > $3 AND m.media_type = 'music'
		  AND mf.missing_since IS NULL`+accessFilter+`
		GROUP BY m.id
		ORDER BY MAX(ps.last_played_at) DESC
		LIMIT $2
	`, userID, limit, time.Now().Add(-recentMusicWindow))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	items := []recentMusicItem{}
	for rows.Next() {
		var item recentMusicItem
		if err := rows.Scan(&item.ID, &item.LibraryID, &item.Title, &item.Overview, &item.ReleaseDate,
			&item.PosterURL, &item.BackdropURL, &item.MediaType, &item.AlbumArtist, &item.MetadataLocked,
			&item.CreatedAt, &item.UpdatedAt, &item.LastPlayedAt); err != nil {
			s.logDebug("music: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	c.JSON(http.StatusOK, items)
}
