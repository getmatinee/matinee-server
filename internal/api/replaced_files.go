// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Lets a client keep the file id it holds after a scan found another version, by answering for the file that took over

package api

import (
	"database/sql"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The id itself when nothing replaced the file. A playback under way moves with it, so its next report is not taken for one from another file
func (s *Server) currentFile(c *gin.Context, fileID uuid.UUID) uuid.UUID {
	var successor uuid.UUID
	err := s.db.QueryRowContext(c.Request.Context(), `SELECT media_file_id FROM replaced_files WHERE old_file_id = $1`, fileID).Scan(&successor)
	if err != nil {
		if err != sql.ErrNoRows {
			s.logDebug("replaced files: lookup of %s failed: %v", fileID, err)
		}
		return fileID
	}
	if userID, ok := s.currentUserID(c); ok {
		s.moveAttempt(attemptKey(userID.String(), fileID.String()), attemptKey(userID.String(), successor.String()))
	}
	return successor
}

func (s *Server) moveAttempt(from, to string) {
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	record, held := s.attempts.current[from]
	if !held {
		return
	}
	delete(s.attempts.current, from)
	if known, taken := s.attempts.current[to]; !taken || record.seen.After(known.seen) {
		s.attempts.current[to] = record
	}
}

func (s *Server) followReplaced(param string) gin.HandlerFunc {
	return func(c *gin.Context) {
		for i := range c.Params {
			if c.Params[i].Key != param {
				continue
			}
			if fileID, err := uuid.Parse(c.Params[i].Value); err == nil {
				c.Params[i].Value = s.currentFile(c, fileID).String()
			}
		}
	}
}

func (s *Server) parseCurrentFile(c *gin.Context, raw string) (uuid.UUID, error) {
	fileID, err := uuid.Parse(raw)
	if err != nil {
		return fileID, err
	}
	return s.currentFile(c, fileID), nil
}
