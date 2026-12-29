// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The genre listing endpoint, scoped to genres whose titles the caller can open

package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) listGenres(c *gin.Context) {
	mediaType := strings.TrimSpace(c.Query("type"))
	libraryID := strings.TrimSpace(c.Query("library_id"))
	window := pageQuery(c, maxListLimit)
	// Always joined, since a genre only its hidden titles carry is a dead end wherever it is offered
	scope := `
		FROM genres g
		JOIN media_genres mg ON mg.genre_id = g.id
		JOIN media m ON m.id = mg.media_id
		WHERE 1 = 1`
	args := []any{}
	// The documentaries page lists single documentaries and documentary series together
	if mediaType == "documentary" {
		scope += " AND m.media_type IN " + mediatype.DocumentarySQL
	} else if mediaType != "" {
		scope += fmt.Sprintf(" AND m.media_type = $%d", len(args)+1)
		args = append(args, mediaType)
	}
	if libraryID != "" {
		id, err := uuid.Parse(libraryID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library_id"})
			return
		}
		scope += fmt.Sprintf(" AND m.library_id = $%d", len(args)+1)
		args = append(args, id)
	}
	scope, args = s.appendContentFilters(c, scope, args, defaultMediaCols)
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(DISTINCT g.id)`+scope, args...).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query genres"})
		return
	}
	query := `SELECT DISTINCT g.id, g.name, g.created_at` + scope +
		fmt.Sprintf(` ORDER BY g.name, g.id LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2)
	args = append(args, window.limit, window.offset())
	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query genres"})
		return
	}
	defer rows.Close()

	var genres []models.Genre
	for rows.Next() {
		var g models.Genre
		err := rows.Scan(&g.ID, &g.Name, &g.CreatedAt)
		if err != nil {
			s.logDebug("genres: skipped a row that failed to scan: %v", err)
			continue
		}
		genres = append(genres, g)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query genres"})
		return
	}

	setTotalCount(c, total)
	c.JSON(http.StatusOK, genres)
}
