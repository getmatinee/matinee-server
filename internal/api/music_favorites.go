// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-user favorite music tracks, keyed by media file

package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) listFavoriteTracks(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	scope := `
		FROM favorite_tracks ft
		JOIN media_files mf ON mf.id = ft.media_file_id
		JOIN media m ON mf.media_id = m.id
		WHERE ft.user_id = $1 AND m.media_type = 'music'
	`
	args := []any{userID}
	scope, args = s.appendContentFilters(c, scope, args, collectionMediaCols)
	s.respondTrackPage(c, scope, ` ORDER BY ft.added_at DESC, mf.id`, args, pageQuery(c, maxListLimit))
}

func (s *Server) listFavoriteTrackIDs(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	rows, err := s.db.Query(`SELECT media_file_id FROM favorite_tracks WHERE user_id = $1`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	ids, err := s.scanIDList(rows, "music favorites")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, ids)
}

// The file must exist, belong to one music album and be visible to the caller
func (s *Server) favoriteTrackTarget(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return uuid.Nil, uuid.Nil, false
	}
	fileID, err := uuid.Parse(c.Param("media_file_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return uuid.Nil, uuid.Nil, false
	}
	var mediaType string
	if err := s.db.QueryRow(`
		SELECT m.media_type FROM media_files mf JOIN media m ON mf.media_id = m.id WHERE mf.id = $1
	`, fileID).Scan(&mediaType); err != nil || mediaType != "music" || !s.requestCanAccessMediaFile(c, fileID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Track not found"})
		return uuid.Nil, uuid.Nil, false
	}
	return userID, fileID, true
}

func (s *Server) addFavoriteTrack(c *gin.Context) {
	userID, fileID, ok := s.favoriteTrackTarget(c)
	if !ok {
		return
	}
	if _, err := s.db.Exec(`
		INSERT INTO favorite_tracks (user_id, media_file_id) VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, userID, fileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "favorited"})
}

func (s *Server) removeFavoriteTrack(c *gin.Context) {
	userID, fileID, ok := s.favoriteTrackTarget(c)
	if !ok {
		return
	}
	if _, err := s.db.Exec(`
		DELETE FROM favorite_tracks WHERE user_id = $1 AND media_file_id = $2
	`, userID, fileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}
