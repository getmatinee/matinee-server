// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The trailers and extras of a film or series, and the provider's trailer link, for the rail on its detail page

package api

import (
	"database/sql"
	"net/http"
	"os"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// An empty title means the client names the extra by its kind. still_url is absent until a scan rendered the picture
type mediaExtra struct {
	ID              string  `json:"id"`
	ExtraType       string  `json:"extra_type"`
	Title           string  `json:"title"`
	DurationSeconds *int    `json:"duration_seconds,omitempty"`
	Width           *int    `json:"width,omitempty"`
	Height          *int    `json:"height,omitempty"`
	StillURL        *string `json:"still_url,omitempty"`
}

// Trailers lead, then the kinds in the order the rail shows them
var extraTypeOrder = `CASE extra_type
	WHEN '` + mediatype.ExtraTrailer + `' THEN 0
	WHEN '` + mediatype.ExtraFeaturette + `' THEN 1
	WHEN '` + mediatype.ExtraBehindTheScenes + `' THEN 2
	WHEN '` + mediatype.ExtraDeletedScene + `' THEN 3
	WHEN '` + mediatype.ExtraInterview + `' THEN 4
	WHEN '` + mediatype.ExtraScene + `' THEN 5
	WHEN '` + mediatype.ExtraShort + `' THEN 6
	ELSE 7 END`

func (s *Server) getMediaExtras(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}
	userID, _ := s.currentUserID(c)
	var trailerURL, trailers, language sql.NullString
	if err := s.db.QueryRow(`SELECT m.trailer_url, m.trailers, (SELECT ui_language FROM users WHERE id = $2) FROM media m WHERE m.id = $1`, mediaID, userID).
		Scan(&trailerURL, &trailers, &language); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	rows, err := s.db.Query(`
		SELECT id, extra_type, title, duration_seconds, width, height
		FROM media_extras
		WHERE media_id = $1
		ORDER BY `+extraTypeOrder+`, title, file_path
	`, mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()
	extras := []mediaExtra{}
	for rows.Next() {
		var extra mediaExtra
		var duration, width, height sql.NullInt32
		if err := rows.Scan(&extra.ID, &extra.ExtraType, &extra.Title, &duration, &width, &height); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		extra.DurationSeconds = nullableIntPtr(duration)
		extra.Width = nullableIntPtr(width)
		extra.Height = nullableIntPtr(height)
		extra.StillURL = s.extraStillURL(extra.ID)
		extras = append(extras, extra)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	var trailer *string
	if s.onlineTrailers() {
		if link := metadata.TrailerFor(metadata.DecodeTrailers(trailers.String), language.String, trailerURL.String); link != "" {
			trailer = &link
		}
	}
	c.JSON(http.StatusOK, gin.H{"trailer_url": trailer, "trailer_in_app_only": requestKidsModeActive(c), "extras": extras})
}

// The version is the still's own time, so a picture rendered again after the file changed is never served from an old cache entry
func (s *Server) extraStillURL(id string) *string {
	info, err := os.Stat(transcode.ExtraStillPath(s.config.MetadataCachePath, id))
	if err != nil {
		return nil
	}
	value := "/api/extras/" + id + "/still?v=" + strconv.FormatInt(info.ModTime().Unix(), 10)
	return &value
}

// Takes the asset or device token every image URL carries, and answers only those who may play the extra itself
func (s *Server) serveExtraStill(c *gin.Context) {
	viewer, ok := s.authorizeAssetRequest(c)
	if !ok {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid extra ID"})
		return
	}
	if !s.isExtraFile(id) || !s.canAccess(viewer.userID, kindMediaFile, id, viewer.kids, !viewer.admin, true) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Still not found"})
		return
	}
	path := transcode.ExtraStillPath(s.config.MetadataCachePath, id.String())
	if _, err := os.Stat(path); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Still not found"})
		return
	}
	s.serveArtwork(c, path)
}

func nullableIntPtr(v sql.NullInt32) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int32)
	return &n
}
