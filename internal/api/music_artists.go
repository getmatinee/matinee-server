// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Artist browsing for music libraries, grouped from the albums' album_artist

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type musicArtistResponse struct {
	Name       string  `json:"name"`
	AlbumCount int     `json:"album_count"`
	PosterURL  *string `json:"poster_url,omitempty"`
}

// The newest album's spelling names an artist, in the artist list and in music search
func artistNameExpr() string {
	return database.SQLDialect().FirstOrdered("m.album_artist",
		"m.release_date DESC NULLS LAST, m.created_at DESC")
}

// The dialect fold keeps case-insensitive grouping true for non-ASCII names on SQLite, whose lower folds only ASCII
func artistGroupExpr() string {
	return database.SQLDialect().Fold("m.album_artist")
}

func artistPosterExpr() string {
	return database.SQLDialect().FirstOrdered("NULLIF(m.poster_url, '')",
		"m.release_date DESC NULLS LAST, m.created_at DESC")
}

// Starts at FROM. A nil library covers every visible library, and an empty search matches every artist
func (s *Server) musicArtistScope(c *gin.Context, libraryID *uuid.UUID, search string) (string, []any) {
	scope := `
		FROM media m
		WHERE m.media_type = 'music'
		  AND COALESCE(m.album_artist, '') != ''
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = m.id)
	`
	args := []any{}
	if libraryID != nil {
		scope += fmt.Sprintf(" AND m.library_id = $%d", len(args)+1)
		args = append(args, *libraryID)
	}
	if term := strings.TrimSpace(search); term != "" {
		predicate, searchArgs := database.SearchPredicate([]string{"m.album_artist"}, len(args)+1, term)
		scope += " AND " + predicate
		args = append(args, searchArgs...)
	}
	return s.appendContentFilters(c, scope, args, defaultMediaCols)
}

func (s *Server) musicArtistCount(c *gin.Context, libraryID *uuid.UUID, search string) (int, error) {
	scope, args := s.musicArtistScope(c, libraryID, search)
	var total int
	err := s.db.QueryRow(`SELECT COUNT(DISTINCT `+artistGroupExpr()+`) `+scope, args...).Scan(&total)
	return total, err
}

func (s *Server) musicArtistPage(c *gin.Context, libraryID *uuid.UUID, search string, limit, offset int) ([]musicArtistResponse, error) {
	scope, args := s.musicArtistScope(c, libraryID, search)
	order := artistGroupExpr()
	if strings.TrimSpace(search) != "" {
		rank, rankArgs := database.SearchRank("m.album_artist", len(args)+1, search)
		args = append(args, rankArgs...)
		order = "MIN(" + rank + "), " + order
	}
	query := `SELECT ` + artistNameExpr() + `, COUNT(*), ` + artistPosterExpr() + scope +
		` GROUP BY ` + artistGroupExpr() + ` ORDER BY ` + order
	if limit > 0 {
		query += ` LIMIT ` + strconv.Itoa(limit) + ` OFFSET ` + strconv.Itoa(offset)
	}
	return s.queryMusicArtists(query, args)
}

// Keys are folded names as artistGroupExpr groups them, and the answer keeps their order
func (s *Server) musicArtistsByKey(c *gin.Context, keys []string) ([]musicArtistResponse, error) {
	scope, args := s.musicArtistScope(c, nil, "")
	start := len(args) + 1
	scope += " AND " + artistGroupExpr() + " IN " + database.In(start, len(keys))
	args = database.Expand(args, keys)
	return s.queryMusicArtists(`SELECT `+artistNameExpr()+`, COUNT(*), `+artistPosterExpr()+scope+
		` GROUP BY `+artistGroupExpr()+` ORDER BY `+listPosition(artistGroupExpr(), start, len(keys)), args)
}

func (s *Server) queryMusicArtists(query string, args []any) ([]musicArtistResponse, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	artists := []musicArtistResponse{}
	for rows.Next() {
		var a musicArtistResponse
		var poster sql.NullString
		if err := rows.Scan(&a.Name, &a.AlbumCount, &poster); err != nil {
			return nil, err
		}
		if poster.Valid {
			a.PosterURL = &poster.String
		}
		artists = append(artists, a)
	}
	return artists, rows.Err()
}

func (s *Server) listMusicArtists(c *gin.Context) {
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return
	}

	window := pageQuery(c, maxListLimit)
	total, err := s.musicArtistCount(c, libraryID, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	artists, err := s.musicArtistPage(c, libraryID, "", window.limit, window.offset())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	setTotalCount(c, total)
	c.JSON(http.StatusOK, artists)
}
