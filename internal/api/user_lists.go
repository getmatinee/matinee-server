// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-user custom lists, covering list CRUD and list item management

package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type userListResponse struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	IsFavorites bool      `json:"is_favorites"`
	IsPublic    bool      `json:"is_public"`
	Owner       bool      `json:"owner"`
	ItemCount   int       `json:"item_count"`
	Contains    bool      `json:"contains"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CoverURLs   []string  `json:"cover_urls,omitempty"`
}

// With a media_id query param each list reports whether it holds that item, which "Add to list" relies on
func (s *Server) listUserLists(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var mediaID uuid.UUID
	hasMedia := false
	if v := strings.TrimSpace(c.Query("media_id")); v != "" {
		if parsed, err := uuid.Parse(v); err == nil {
			mediaID = parsed
			hasMedia = true
		}
	}
	window := pageQuery(c, maxListLimit)
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_lists ul WHERE `+userListShareScope.accessSQL("ul", 1, false), userID).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load lists"})
		return
	}
	access := accessPredicate(c, collectionMediaCols, 1)
	covers := coverCandidates(`user_list_items cli
			JOIN media m ON m.id = cli.media_id
			WHERE cli.list_id = ul.id`, "cli.position", "cli.added_at", access)
	rows, err := s.db.Query(`
		SELECT ul.id, ul.name, ul.description, ul.is_favorites, ul.is_public, (ul.user_id = $1) AS owner,
		       (SELECT COUNT(*) FROM user_list_items i
		        JOIN media m ON m.id = i.media_id
		        WHERE i.list_id = ul.id AND `+access+`),
		       ($2 AND EXISTS (SELECT 1 FROM user_list_items c WHERE c.list_id = ul.id AND c.media_id = $3)),
		       ul.created_at, ul.updated_at, `+covers+`
		FROM user_lists ul
		WHERE `+userListShareScope.accessSQL("ul", 1, false)+`
		ORDER BY owner DESC, ul.is_favorites DESC, ul.created_at, ul.id
		LIMIT $4 OFFSET $5
	`, userID, hasMedia, mediaID, window.limit, window.offset())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load lists"})
		return
	}
	defer rows.Close()
	lists := []userListResponse{}
	for rows.Next() {
		var l userListResponse
		var desc, coverURLs sql.NullString
		if err := rows.Scan(&l.ID, &l.Name, &desc, &l.IsFavorites, &l.IsPublic, &l.Owner, &l.ItemCount, &l.Contains, &l.CreatedAt, &l.UpdatedAt, &coverURLs); err != nil {
			s.logDebug("user lists: skipped a row that failed to scan: %v", err)
			continue
		}
		l.CoverURLs = splitCoverList(coverURLs)
		if desc.Valid {
			l.Description = &desc.String
		}
		lists = append(lists, l)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load lists"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"lists": lists, "total": total, "page": window.page, "limit": window.limit})
}

func (s *Server) createUserList(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !bindJSON(c, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Name required"})
		return
	}
	id := uuid.New()
	if _, err := s.db.Exec(`
		INSERT INTO user_lists (id, user_id, name, description) VALUES ($1, $2, $3, $4)
	`, id, userID, name, database.NullIfBlank(body.Description)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create list"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id, "name": name})
}

// Items pass the caller's own library grants on top of the list's view access
func (s *Server) getUserList(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	allowed, err := s.userCanViewCollection(userListShareScope, userID, listID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load list"})
		return
	}
	if !allowed {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found"})
		return
	}
	var l userListResponse
	var desc sql.NullString
	err = s.db.QueryRow(`
		SELECT id, name, description, is_favorites, is_public, (user_id = $2) AS owner, created_at, updated_at
		FROM user_lists WHERE id = $1
	`, listID, userID).Scan(&l.ID, &l.Name, &desc, &l.IsFavorites, &l.IsPublic, &l.Owner, &l.CreatedAt, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load list"})
		return
	}
	if desc.Valid {
		l.Description = &desc.String
	}

	itemsQuery := `
		SELECT m.id, m.library_id, m.title, m.overview, m.release_date, m.poster_url, m.backdrop_url,
		       m.media_type, m.rating_average, m.duration_minutes, m.missing_since IS NOT NULL, ` + squarePosterSQL + `
		FROM user_list_items li
		JOIN media m ON m.id = li.media_id
		WHERE li.list_id = $1`
	itemsArgs := []any{listID}
	itemsQuery, itemsArgs = s.appendContentFilters(c, itemsQuery, itemsArgs, collectionMediaCols)
	itemsQuery += ` ORDER BY li.position, li.added_at`
	rows, err := s.db.Query(itemsQuery, itemsArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load items"})
		return
	}
	defer rows.Close()
	items := []gin.H{}
	for rows.Next() {
		var id, mediaType string
		var libraryID sql.NullString
		var title string
		var overview, poster, backdrop sql.NullString
		var releaseDate sql.NullTime
		var rating sql.NullFloat64
		var duration sql.NullInt32
		var unavailable, square bool
		if err := rows.Scan(&id, &libraryID, &title, &overview, &releaseDate, &poster, &backdrop, &mediaType, &rating, &duration, &unavailable, &square); err != nil {
			s.logDebug("user lists: skipped a row that failed to scan: %v", err)
			continue
		}
		item := gin.H{"id": id, "title": title, "media_type": mediaType}
		if unavailable {
			item["unavailable"] = true
		}
		if square {
			item["square_poster"] = true
		}
		if libraryID.Valid {
			item["library_id"] = libraryID.String
		}
		if overview.Valid {
			item["overview"] = overview.String
		}
		if poster.Valid {
			item["poster_url"] = poster.String
		}
		if backdrop.Valid {
			item["backdrop_url"] = backdrop.String
		}
		if releaseDate.Valid {
			item["release_date"] = releaseDate.Time
		}
		if rating.Valid {
			item["rating_average"] = rating.Float64
		}
		if duration.Valid {
			item["duration_minutes"] = duration.Int32
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load items"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"list": l, "items": items})
}

func (s *Server) updateUserList(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	// Absent is_public leaves the stored flag alone, so a plain rename never silently unshares a public list
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		IsPublic    *bool  `json:"is_public"`
	}
	if !bindJSON(c, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Name required"})
		return
	}
	isPublic := body.IsPublic != nil && *body.IsPublic
	res, err := s.db.Exec(`
		UPDATE user_lists SET name = $3, description = $4,
		       is_public = CASE WHEN $5 THEN $6 ELSE is_public END,
		       updated_at = NOW()
		WHERE id = $1 AND user_id = $2 AND is_favorites = FALSE
	`, listID, userID, name, database.NullIfBlank(body.Description), body.IsPublic != nil, isPublic)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update list"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "List updated"})
}

// Favorites lists cannot be deleted
func (s *Server) deleteUserList(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	res, err := s.db.Exec(`DELETE FROM user_lists WHERE id = $1 AND user_id = $2 AND is_favorites = FALSE`, listID, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete list"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found or not deletable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "List deleted"})
}

// Adding an item twice is a no-op
func (s *Server) addUserListItem(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	var body struct {
		MediaID string `json:"media_id"`
	}
	if !bindJSON(c, &body) {
		return
	}
	mediaID, err := uuid.Parse(body.MediaID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_id"})
		return
	}
	var owns bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM user_lists WHERE id = $1 AND user_id = $2)`, listID, userID).Scan(&owns); err != nil || !owns {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found"})
		return
	}
	if !s.requestCanAccessMedia(c, mediaID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if _, err := s.db.Exec(`
		INSERT INTO user_list_items (list_id, media_id, position)
		VALUES ($1, $2, COALESCE((SELECT MAX(position) + 1 FROM user_list_items WHERE list_id = $1), 0))
		ON CONFLICT (list_id, media_id) DO NOTHING
	`, listID, mediaID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not add item"})
		return
	}
	_, _ = s.db.Exec(`UPDATE user_lists SET updated_at = NOW() WHERE id = $1`, listID)
	c.JSON(http.StatusOK, gin.H{"message": "added"})
}

func (s *Server) removeUserListItem(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	mediaID, err := uuid.Parse(c.Param("mediaId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	var owns bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM user_lists WHERE id = $1 AND user_id = $2)`, listID, userID).Scan(&owns); err != nil || !owns {
		c.JSON(http.StatusNotFound, gin.H{"error": "List not found"})
		return
	}
	if _, err := s.db.Exec(`DELETE FROM user_list_items WHERE list_id = $1 AND media_id = $2`, listID, mediaID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove item"})
		return
	}
	_, _ = s.db.Exec(`UPDATE user_lists SET updated_at = NOW() WHERE id = $1`, listID)
	c.JSON(http.StatusOK, gin.H{"message": "removed"})
}
