// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Serves the detected intro and outro skip markers of one media file to the players

package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) getPlaybackMarkers(c *gin.Context) {
	fileID, err := uuid.Parse(c.Param("media_file_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}
	if !s.requestCanPlayMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	rows, err := s.db.Query(`
		SELECT segment_type, start_seconds, end_seconds
		FROM media_segments
		WHERE media_file_id = $1
	`, fileID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	resp := gin.H{"recap": nil, "intro": nil, "outro": nil}
	for rows.Next() {
		var segmentType string
		var start, end float64
		if err := rows.Scan(&segmentType, &start, &end); err != nil {
			s.logDebug("playback markers: skipped a row that failed to scan: %v", err)
			continue
		}
		if segmentType == "recap" || segmentType == "intro" || segmentType == "outro" {
			resp[segmentType] = gin.H{"start": start, "end": end}
		}
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	c.JSON(http.StatusOK, resp)
}
