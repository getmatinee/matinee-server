// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The subtitle timing offset a viewer set for one file, remembered per account and applied by the client or by the subtitle routes

package api

import (
	"net/http"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/stream"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Five minutes either way covers a subtitle made for another cut of the film, and anything further is a wrong file
const subtitleOffsetLimitMs = 5 * 60 * 1000

func clampSubtitleOffset(ms int) int {
	return min(max(ms, -subtitleOffsetLimitMs), subtitleOffsetLimitMs)
}

// Zero when none is stored or the lookup fails, since a lost offset only costs the viewer one more adjustment
func (s *Server) subtitleOffset(userID, fileID uuid.UUID) int {
	var offset int
	if err := s.db.QueryRow(`SELECT offset_ms FROM subtitle_offsets WHERE user_id = $1 AND media_file_id = $2`, userID, fileID).Scan(&offset); err != nil {
		return 0
	}
	return offset
}

func (s *Server) subtitleOffsetOf(userID string, fileID uuid.UUID) int {
	parsed, err := uuid.Parse(userID)
	if err != nil {
		return 0
	}
	return s.subtitleOffset(parsed, fileID)
}

// Unparsable values read as no offset, because the parameter only ever moves subtitles and never decides access
func subtitleOffsetQuery(c *gin.Context) int {
	ms, err := strconv.Atoi(c.Query(stream.SubtitleOffsetParam))
	if err != nil {
		return 0
	}
	return clampSubtitleOffset(ms)
}

func (s *Server) subtitleOffsetTarget(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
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
	if !s.requestCanAccessMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return uuid.Nil, uuid.Nil, false
	}
	return userID, fileID, true
}

func (s *Server) getSubtitleOffset(c *gin.Context) {
	userID, fileID, ok := s.subtitleOffsetTarget(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"media_file_id": fileID.String(), "offset_ms": s.subtitleOffset(userID, fileID)})
}

// Zero deletes the row, so only files somebody actually adjusted carry one
func (s *Server) putSubtitleOffset(c *gin.Context) {
	userID, fileID, ok := s.subtitleOffsetTarget(c)
	if !ok {
		return
	}
	var req struct {
		OffsetMs *int `json:"offset_ms" binding:"required"`
	}
	if !bindJSON(c, &req) {
		return
	}
	offset := clampSubtitleOffset(*req.OffsetMs)
	var err error
	if offset == 0 {
		_, err = s.db.Exec(`DELETE FROM subtitle_offsets WHERE user_id = $1 AND media_file_id = $2`, userID, fileID)
	} else {
		_, err = s.db.Exec(`
			INSERT INTO subtitle_offsets (user_id, media_file_id, offset_ms, updated_at) VALUES ($1, $2, $3, NOW())
			ON CONFLICT (user_id, media_file_id) DO UPDATE SET offset_ms = EXCLUDED.offset_ms, updated_at = NOW()
		`, userID, fileID, offset)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the subtitle offset"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"media_file_id": fileID.String(), "offset_ms": offset})
}
