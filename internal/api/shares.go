// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sharing for playlists and user lists, which share one model of owner, optional public flag and join table of users

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// publicCol is empty for kinds without a public flag, and shareableExpr must hold for a row to be shareable
type shareScope struct {
	noun          string
	table         string
	ownerCol      string
	shareTable    string
	shareFK       string
	publicCol     string
	shareableExpr string
}

var playlistShareScope = shareScope{
	noun:          "playlist",
	table:         "playlists",
	ownerCol:      "owner_id",
	shareTable:    "playlist_shares",
	shareFK:       "playlist_id",
	publicCol:     "is_public",
	shareableExpr: "TRUE",
}

var userListShareScope = shareScope{
	noun:          "list",
	table:         "user_lists",
	ownerCol:      "user_id",
	shareTable:    "user_list_shares",
	shareFK:       "list_id",
	publicCol:     "is_public",
	shareableExpr: "NOT is_favorites",
}

// arg is the user id placeholder. Listings keep includePublic off, or public collections would appear in every overview
func (sc shareScope) accessSQL(alias string, arg int, includePublic bool) string {
	public := ""
	if includePublic && sc.publicCol != "" {
		public = fmt.Sprintf(" OR %s.%s", alias, sc.publicCol)
	}
	return fmt.Sprintf(
		`(%[1]s.%[2]s = $%[3]d%[4]s OR EXISTS (SELECT 1 FROM %[5]s sh WHERE sh.%[6]s = %[1]s.id AND sh.user_id = $%[3]d))`,
		alias, sc.ownerCol, arg, public, sc.shareTable, sc.shareFK)
}

// Viewable by the owner, by anyone when public, and by explicit shares. A missing collection is false without an error, so callers answer it like a hidden one
func (s *Server) userCanViewCollection(sc shareScope, userID, id uuid.UUID) (bool, error) {
	var allowed bool
	err := s.db.QueryRow(
		`SELECT `+sc.accessSQL("t", 2, true)+` FROM `+sc.table+` t WHERE t.id = $1`,
		id, userID).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return allowed, nil
}

// Only a failed query is an error, so callers answer 404 for a missing collection and 500 for a database failure
func (s *Server) collectionOwner(sc shareScope, userID, id uuid.UUID) (owner, shareable, exists bool, err error) {
	var ownerID uuid.UUID
	err = s.db.QueryRow(
		`SELECT `+sc.ownerCol+`, `+sc.shareableExpr+` FROM `+sc.table+` WHERE id = $1`,
		id).Scan(&ownerID, &shareable)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	return ownerID == userID, shareable, true, nil
}

// Owner-only, and a non-owner viewer gets 403 rather than the write path's 404 so the UI can say why
func (s *Server) getCollectionShares(sc shareScope) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, id, ok := s.userAndPathID(c, sc.noun)
		if !ok {
			return
		}
		owner, shareable, exists, err := s.collectionOwner(sc, userID, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load users"})
			return
		}
		if !exists {
			c.JSON(http.StatusNotFound, gin.H{"error": sc.noun + " not found"})
			return
		}
		if !owner {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can manage sharing"})
			return
		}
		if !shareable {
			c.JSON(http.StatusBadRequest, gin.H{"error": "This " + sc.noun + " cannot be shared"})
			return
		}
		rows, err := s.db.Query(`
			SELECT u.id, u.username, u.email,
			       EXISTS (SELECT 1 FROM `+sc.shareTable+` sh WHERE sh.`+sc.shareFK+` = $1 AND sh.user_id = u.id) AS shared
			FROM users u WHERE u.id <> $2 ORDER BY u.username
		`, id, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load users"})
			return
		}
		defer rows.Close()
		type shareRow struct {
			ID       uuid.UUID `json:"id"`
			Username string    `json:"username"`
			Email    string    `json:"email,omitempty"`
			Shared   bool      `json:"shared"`
		}
		admin := isAdminContext(c)
		shares := []shareRow{}
		for rows.Next() {
			var r shareRow
			if err := rows.Scan(&r.ID, &r.Username, &r.Email, &r.Shared); err != nil {
				s.logDebug("collection shares: skipped a row that failed to scan: %v", err)
				continue
			}
			if !admin {
				r.Email = ""
			}
			shares = append(shares, r)
		}
		if err := rows.Err(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load users"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"users": shares})
	}
}

// Replaces the share set in one transaction, skipping the owner's own id and unparseable entries
func (s *Server) updateCollectionShares(sc shareScope) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, id, ok := s.userAndPathID(c, sc.noun)
		if !ok {
			return
		}
		owner, shareable, exists, err := s.collectionOwner(sc, userID, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update sharing"})
			return
		}
		if !exists || !owner {
			c.JSON(http.StatusNotFound, gin.H{"error": sc.noun + " not found"})
			return
		}
		if !shareable {
			c.JSON(http.StatusBadRequest, gin.H{"error": "This " + sc.noun + " cannot be shared"})
			return
		}
		var body struct {
			UserIDs []string `json:"user_ids"`
		}
		if !bindJSON(c, &body) {
			return
		}
		tx, err := s.db.Begin()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update sharing"})
			return
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		if _, err := tx.Exec(`DELETE FROM `+sc.shareTable+` WHERE `+sc.shareFK+` = $1`, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update sharing"})
			return
		}
		for _, uidStr := range body.UserIDs {
			uid, perr := uuid.Parse(uidStr)
			if perr != nil || uid == userID {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO `+sc.shareTable+` (`+sc.shareFK+`, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, uid); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update sharing"})
				return
			}
		}
		if err := tx.Commit(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update sharing"})
			return
		}
		committed = true
		c.JSON(http.StatusOK, gin.H{"message": "Sharing updated"})
	}
}
