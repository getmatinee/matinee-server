// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Book series editing. Series aggregate media rows, and a pinned cover lives in book_series_meta

package api

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) updateBookSeries(c *gin.Context) {
	var body struct {
		LibraryID string  `json:"library_id"`
		Name      string  `json:"name"`
		NewName   *string `json:"new_name"`
		PosterURL *string `json:"poster_url"`
	}
	if !bindJSON(c, &body) {
		return
	}
	libraryID, err := uuid.Parse(body.LibraryID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Series name required"})
		return
	}

	finalName := name
	renamed := false
	if body.NewName != nil {
		newName := strings.TrimSpace(*body.NewName)
		if newName == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Series name required"})
			return
		}
		if newName != name {
			finalName = newName
			renamed = true
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update series"})
		return
	}
	defer func() { _ = tx.Rollback() }()

	if renamed {
		// Renaming onto a name another series already uses merges the two, which unifies differently spelled rips
		if err := mergeBookSeries(tx, libraryID, name, finalName); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not rename series"})
			return
		}
	}

	if body.PosterURL != nil {
		poster := strings.TrimSpace(*body.PosterURL)
		if poster == "" {
			// Empty means back to the derived cover, the newest book's poster
			if _, err := tx.Exec(`DELETE FROM book_series_meta WHERE library_id = $1 AND name = $2`, libraryID, finalName); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save series cover"})
				return
			}
		} else if _, err := tx.Exec(`
			INSERT INTO book_series_meta (library_id, name, poster_url, updated_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (library_id, name) DO UPDATE SET poster_url = EXCLUDED.poster_url, updated_at = NOW()
		`, libraryID, finalName, poster); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save series cover"})
			return
		}
	}

	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update series"})
		return
	}

	if renamed {
		s.rewriteBookSeriesNFOs(libraryID, finalName)
	}
	c.JSON(http.StatusOK, gin.H{"name": finalName})
}

// The loser's cover row goes too, or it would resurrect the merged-away series. The caller commits
func mergeBookSeries(tx *sql.Tx, libraryID uuid.UUID, from, to string) error {
	if _, err := tx.Exec(`
		UPDATE media SET book_series = $1, updated_at = NOW()
		WHERE library_id = $2 AND media_type = 'audiobook' AND book_series = $3
	`, to, libraryID, from); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM book_series_meta WHERE library_id = $1 AND name = $2`, libraryID, from)
	return err
}

func (s *Server) rewriteBookSeriesNFOs(libraryID uuid.UUID, name string) {
	library, err := s.loadLibrary(libraryID)
	if err != nil || !s.metadataSettingsForLibrary(library).WriteNFO {
		return
	}
	rows, err := s.db.Query(`
		SELECT m.id, (
			SELECT mf.file_path FROM media_files mf
			WHERE mf.media_id = m.id ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
		)
		FROM media m
		WHERE m.library_id = $1 AND m.media_type = 'audiobook' AND m.book_series = $2
	`, libraryID, name)
	if err != nil {
		return
	}
	defer rows.Close()
	type bookRef struct {
		id   uuid.UUID
		path sql.NullString
	}
	var books []bookRef
	for rows.Next() {
		var ref bookRef
		if err := rows.Scan(&ref.id, &ref.path); err != nil {
			s.logDebug("series rename: skipped a row that failed to scan: %v", err)
			continue
		}
		books = append(books, ref)
	}
	if rows.Err() != nil {
		return
	}
	for _, ref := range books {
		fullPath := mediapath.Resolve(s.config.MediaPath, ref.path.String)
		if fullPath == "" {
			continue
		}
		if err := metadata.WriteAlbumNFOFromDB(s.bgCtx(), s.db, ref.id, fullPath, metadata.ArtworkPaths{}, metadata.FillNFO); err != nil {
			s.logDebug("series rename: NFO rewrite failed for %s: %v", ref.id, err)
		}
	}
}

// Returns only a pinned cover, and without library_id the newest pin across libraries wins
func (s *Server) getBookSeriesMeta(c *gin.Context) {
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Series name required"})
		return
	}
	query := `
		SELECT poster_url FROM book_series_meta
		WHERE name = $1 AND poster_url IS NOT NULL
	`
	args := []any{name}
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return
	}
	if libraryID != nil {
		query += ` AND library_id = $2`
		args = append(args, *libraryID)
	}
	query += ` ORDER BY updated_at DESC LIMIT 1`
	var poster sql.NullString
	err := s.db.QueryRow(query, args...).Scan(&poster)
	if err != nil || !poster.Valid {
		c.JSON(http.StatusOK, gin.H{})
		return
	}
	c.JSON(http.StatusOK, gin.H{"poster_url": poster.String})
}
