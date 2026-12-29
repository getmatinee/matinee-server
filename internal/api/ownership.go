// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Resolves the calling user from the request context and rewrites the grant join tables

package api

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Runs inside the caller's transaction, so the grant list is replaced whole or not at all
func replaceJoinRows(tx *sql.Tx, table, fixedCol, otherCol string, fixedID uuid.UUID, otherIDs []uuid.UUID) error {
	if _, err := tx.Exec(`DELETE FROM `+table+` WHERE `+fixedCol+` = $1`, fixedID); err != nil {
		return err
	}
	for _, id := range otherIDs {
		if _, err := tx.Exec(
			`INSERT INTO `+table+` (`+fixedCol+`, `+otherCol+`) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			fixedID, id); err != nil {
			return err
		}
	}
	return nil
}

// Skips a row that fails to scan instead of failing the listing, and label tags the debug log
func (s *Server) scanIDList(rows *sql.Rows, label string) ([]string, error) {
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			s.logDebug("%s: skipped a row that failed to scan: %v", label, err)
			continue
		}
		ids = append(ids, id.String())
	}
	return ids, rows.Err()
}

func parseUUIDs(values []string) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(values))
	for _, v := range values {
		if id, err := uuid.Parse(strings.TrimSpace(v)); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// Writes the 401 or 400 response itself, with label naming the resource in the parse error
func (s *Server) userAndPathID(c *gin.Context, label string) (uuid.UUID, uuid.UUID, bool) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return uuid.Nil, uuid.Nil, false
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid " + label + " id"})
		return uuid.Nil, uuid.Nil, false
	}
	return userID, id, true
}

func (s *Server) currentUserID(c *gin.Context) (uuid.UUID, bool) {
	raw, exists := c.Get("user_id")
	if !exists {
		return uuid.Nil, false
	}
	str, ok := raw.(string)
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(str)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}
