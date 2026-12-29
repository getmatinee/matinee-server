// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Manual movie-vs-series reclassification in documentary libraries, persisted per directory so rescans never undo it

package api

import (
	"errors"
	"net/http"
	"path/filepath"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type reclassifyRequest struct {
	Kind string `json:"kind" binding:"required"`
}

func (s *Server) reclassifyAdminMedia(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	var req reclassifyRequest
	if err := c.ShouldBindJSON(&req); err != nil || (req.Kind != "movie" && req.Kind != "series") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Kind must be movie or series"})
		return
	}

	var title, mediaType string
	var libraryID uuid.UUID
	err = s.db.QueryRow(`
		SELECT title, media_type, library_id FROM media WHERE id = $1 AND library_id IS NOT NULL
	`, mediaID).Scan(&title, &mediaType, &libraryID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	library, err := s.loadLibrary(libraryID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Library not found"})
		return
	}
	if library.LibraryType != "documentary" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Reclassify is only available in documentary libraries"})
		return
	}

	currentKind := "movie"
	if mediatype.IsSeries(mediaType) {
		currentKind = "series"
	}
	if currentKind == req.Kind {
		c.JSON(http.StatusOK, gin.H{"status": "unchanged", "media_id": mediaID.String()})
		return
	}

	dirRel, err := s.reclassifyDirFor(mediaID, mediaType)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if _, err := s.db.Exec(`
		INSERT INTO media_kind_overrides (library_id, dir_path, kind)
		VALUES ($1, $2, $3)
		ON CONFLICT (library_id, dir_path) DO UPDATE SET kind = EXCLUDED.kind
	`, library.ID, dirRel, req.Kind); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not store override"})
		return
	}

	if req.Kind == "series" {
		newID, err := s.jobs.ConvertDirToSeries(c.Request.Context(), library, dirRel)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "converted", "media_id": newID.String()})
		return
	}

	newIDs, err := s.jobs.ConvertSeriesToFlat(c.Request.Context(), library, mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ids := make([]string, 0, len(newIDs))
	for _, id := range newIDs {
		ids = append(ids, id.String())
	}
	c.JSON(http.StatusOK, gin.H{"status": "converted", "media_ids": ids})
}

// Flat files directly in a library root have no directory of their own and cannot become a series
func (s *Server) reclassifyDirFor(mediaID uuid.UUID, mediaType string) (string, error) {
	if mediatype.IsSeries(mediaType) {
		var rootPath string
		if err := s.db.QueryRow(`SELECT root_path FROM tv_series WHERE media_id = $1`, mediaID).Scan(&rootPath); err != nil {
			return "", errNoReclassifyDir
		}
		return rootPath, nil
	}
	var filePath string
	if err := s.db.QueryRow(`
		SELECT file_path FROM media_files mf WHERE mf.media_id = $1 ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
	`, mediaID).Scan(&filePath); err != nil {
		return "", errNoReclassifyDir
	}
	dir := filepath.ToSlash(filepath.Dir(filePath))
	if dir == "." || dir == "/" || dir == "" {
		return "", errNoReclassifyDir
	}
	var isRoot bool
	_ = s.db.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM library_paths WHERE TRIM(TRAILING '/' FROM TRIM(LEADING '/' FROM path)) = $1)
	`, dir).Scan(&isRoot)
	if isRoot {
		return "", errNoReclassifyDir
	}
	return dir, nil
}

var errNoReclassifyDir = errors.New("item has no directory of its own to classify")
