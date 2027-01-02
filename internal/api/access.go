// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// SQL predicates and point checks enforcing library access grants and per-device kids mode

package api

import (
	"fmt"
	"net/http"
	"path"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func isAdminContext(c *gin.Context) bool {
	v, _ := c.Get("is_admin")
	admin, _ := v.(bool)
	return admin
}

// Ordinary accounts see the name of a file and never where the server keeps it
func shownPath(c *gin.Context, stored string) string {
	if isAdminContext(c) {
		return stored
	}
	return path.Base(stored)
}

func shownFolder(c *gin.Context, stored *string) *string {
	if isAdminContext(c) {
		return stored
	}
	return nil
}

type mediaCols struct {
	Lib       string
	CertAge   string
	MediaType string
	Missing   string
}

var defaultMediaCols = mediaCols{Lib: "m.library_id", CertAge: "m.certification_age", MediaType: "m.media_type", Missing: "m.missing_since"}
var collectionMediaCols = mediaCols{Lib: "m.library_id", CertAge: "m.certification_age", MediaType: "m.media_type"}

func kidsPredicate(cols mediaCols, placeholder int, active bool) string {
	if cols.CertAge == "" {
		return fmt.Sprintf(`(NOT EXISTS (
			SELECT 1 FROM users cu WHERE cu.id = $%d AND %s AND NOT EXISTS (
				SELECT 1 FROM kids_library_permissions klp
				WHERE klp.user_id = cu.id AND klp.library_id = %s
			)))`, placeholder, sqlBool(active), cols.Lib)
	}
	return fmt.Sprintf(`(NOT EXISTS (
		SELECT 1 FROM users cu WHERE cu.id = $%d AND %s AND NOT (
			EXISTS (SELECT 1 FROM kids_library_permissions klp
			        WHERE klp.user_id = cu.id AND klp.library_id = %s)
			AND ((%s IS NOT NULL AND %s <= cu.kids_max_age) OR %s IN %s)
		)))`, placeholder, sqlBool(active), cols.Lib, cols.CertAge, cols.CertAge, cols.MediaType, mediatype.AudioSQL)
}

func sqlBool(b bool) string {
	if b {
		return "TRUE"
	}
	return "FALSE"
}

func accessPredicate(c *gin.Context, cols mediaCols, placeholder int) string {
	pred := kidsPredicate(cols, placeholder, requestKidsModeActive(c))
	if !isAdminContext(c) {
		pred = database.LibraryGrantSQL(cols.Lib, placeholder) + " AND " + pred
	}
	return pred + missingFilter(cols)
}

func missingFilter(cols mediaCols) string {
	if cols.Missing == "" {
		return ""
	}
	return " AND " + cols.Missing + " IS NULL"
}

type resourceKind int

const (
	kindLibrary resourceKind = iota
	kindMedia
	kindMediaFile
)

func (s *Server) canAccess(userID uuid.UUID, kind resourceKind, id uuid.UUID, kidsActive, requireGrant, requirePresent bool) bool {
	cols := defaultMediaCols
	from := ""
	gone := ""
	switch kind {
	case kindLibrary:
		cols = mediaCols{Lib: "$1"}
	case kindMedia:
		from = " FROM media m WHERE m.id = $1"
		gone = "m.missing_since"
	case kindMediaFile:
		from = " FROM playable_files mf JOIN media m ON mf.media_id = m.id WHERE mf.id = $1"
		gone = "mf.missing_since"
	}
	pred := kidsPredicate(cols, 2, kidsActive)
	if requireGrant {
		pred = database.LibraryGrantSQL(cols.Lib, 2) + " AND " + pred
	}
	if requirePresent && gone != "" {
		pred = "(" + gone + " IS NULL) AND " + pred
	}
	var allowed bool
	if err := s.db.QueryRow("SELECT "+pred+from, id, userID).Scan(&allowed); err != nil {
		return false
	}
	return allowed
}

func (s *Server) requestCanAccess(c *gin.Context, kind resourceKind, id uuid.UUID, requirePresent bool) bool {
	userID, ok := s.currentUserID(c)
	active := requestKidsModeActive(c)
	if isAdminContext(c) {
		return !ok || s.canAccess(userID, kind, id, active, false, requirePresent)
	}
	return ok && s.canAccess(userID, kind, id, active, true, requirePresent)
}

func (s *Server) requestCanAccessLibrary(c *gin.Context, libraryID uuid.UUID) bool {
	return s.requestCanAccess(c, kindLibrary, libraryID, false)
}

func (s *Server) requestCanAccessMediaFile(c *gin.Context, mediaFileID uuid.UUID) bool {
	return s.requestCanAccess(c, kindMediaFile, mediaFileID, false)
}

func (s *Server) requestCanPlayMediaFile(c *gin.Context, mediaFileID uuid.UUID) bool {
	return s.requestCanAccess(c, kindMediaFile, mediaFileID, true)
}

func (s *Server) requestCanAccessMedia(c *gin.Context, mediaID uuid.UUID) bool {
	return s.requestCanAccess(c, kindMedia, mediaID, false)
}

// uuid.Nil owns no grants, so a request that reaches a listing without an account sees nothing rather than everything
func (s *Server) appendContentFilters(c *gin.Context, query string, args []any, cols mediaCols) (string, []any) {
	userID, _ := s.currentUserID(c)
	query += " AND " + accessPredicate(c, cols, len(args)+1)
	return query, append(args, userID)
}

func (s *Server) accessibleMediaFiles(c *gin.Context, fileIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	allowed := make(map[uuid.UUID]bool, len(fileIDs))
	if len(fileIDs) == 0 {
		return allowed, nil
	}
	// uuid.Nil owns no grants and matches no kids profile, so the predicate answers like the point check
	userID, _ := s.currentUserID(c)
	rows, err := s.db.Query(`
		SELECT mf.id
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE `+accessPredicate(c, collectionMediaCols, 1)+`
		  AND mf.id IN `+database.In(2, len(fileIDs)),
		database.Expand([]any{userID}, fileIDs)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		allowed[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return allowed, nil
}

func (s *Server) mediaVisibleToRequest(c *gin.Context, mediaID uuid.UUID) bool {
	if s.requestCanAccess(c, kindMedia, mediaID, true) {
		return true
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
	return false
}

func (s *Server) mediaKnownToRequest(c *gin.Context, mediaID uuid.UUID) bool {
	if s.requestCanAccessMedia(c, mediaID) {
		return true
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
	return false
}
