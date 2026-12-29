// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Manifest and thumbnail endpoints for trickplay, the seek previews

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Next to the metadata cache so previews survive restarts, while the HLS cache may live in /tmp
func (s *Server) trickplayBaseDir() string {
	return s.config.MetadataCachePath
}

// playback is true for a stream token and false for an admin looking on from the insights page
func (s *Server) authorizeTrickplay(c *gin.Context) (id uuid.UUID, playback bool, ok bool) {
	fileID := c.Param("fileId")
	id, err := uuid.Parse(fileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file id"})
		return uuid.Nil, false, false
	}
	token := bearerToken(c)
	if claims, err := s.parseStreamToken(token); err == nil && claims.FileID == fileID {
		// Previews share the segment token's cache entry, so a revoked grant stops them as fast as the video
		if !s.admitStreamClaims(c, claims) {
			return uuid.Nil, false, false
		}
		return id, true, true
	}
	// Admin previews come with an asset token, since a session or device token must never sit in an image URL
	if viewer, ok := s.assetTokenViewer(token); ok {
		if !viewer.admin {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Admin token required"})
			return uuid.Nil, false, false
		}
		if viewer.kids {
			c.JSON(http.StatusForbidden, gin.H{"error": "kids_mode_active"})
			return uuid.Nil, false, false
		}
		return id, false, true
	}
	if !s.authenticateAdminToken(c, authorizationToken(c)) {
		return uuid.Nil, false, false
	}
	return id, false, true
}

// The manifest and the sheets share "/api/trickplay/:fileId/:resource", since gin cannot mix static and param siblings
func (s *Server) serveTrickplay(c *gin.Context) {
	if c.Param("resource") == "manifest" {
		s.getTrickplayManifest(c)
		return
	}
	s.getTrickplayImage(c)
}

// Drops a set made from a source that has since been replaced, whichever endpoint meets it first
func (s *Server) trickplaySet(id uuid.UUID) (inputPath string, manifest *transcode.TrickplayManifest, err error) {
	// An unknown file or one in a library switched off has nothing to show
	inputPath, err = s.getMediaFilePath(id)
	if err != nil {
		return "", nil, err
	}
	if !s.trickplayEnabledForFile(id) {
		return "", nil, sql.ErrNoRows
	}
	manifest, ready := transcode.TrickplayReady(s.trickplayBaseDir(), id.String(), inputPath)
	if !ready {
		if manifest != nil {
			s.removeTrickplaySets([]string{id.String()})
		}
		return inputPath, nil, nil
	}
	return inputPath, manifest, nil
}

// Polling a set that is not ready starts its generation
func (s *Server) getTrickplayManifest(c *gin.Context) {
	id, playback, ok := s.authorizeTrickplay(c)
	if !ok {
		return
	}
	inputPath, manifest, err := s.trickplaySet(id)
	if err != nil {
		// The 404 ends the player's poll
		c.JSON(http.StatusNotFound, gin.H{"error": "No previews for this file"})
		return
	}
	if manifest == nil {
		// Only a viewer arms it, so an admin watching the insights page cannot spend the generation slots
		if playback {
			s.armTrickplayFromPoll(id, inputPath)
		}
		c.JSON(http.StatusOK, gin.H{"ready": false})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ready":        true,
		"interval":     manifest.Interval,
		"count":        manifest.Count,
		"width":        manifest.Width,
		"height":       manifest.Height,
		"columns":      manifest.Columns,
		"rows":         manifest.Rows,
		"url_template": fmt.Sprintf("/api/trickplay/%s/{index}.jpg?v=%d", id, manifest.Published),
	})
}

// Players poll every 15 seconds while a file has no previews, and one line a day is enough to say why
var trickplayRefusalLog = newRateLimiter(1, 24*time.Hour)

// The poll catches every start that was skipped, refused or resumed without a new session. Only video files qualify
func (s *Server) armTrickplayFromPoll(id uuid.UUID, inputPath string) {
	var duration float64
	var videoCodec string
	if err := s.db.QueryRowContext(s.bgCtx(), `SELECT COALESCE(duration_seconds, 0), COALESCE(video_codec, '') FROM media_files WHERE id = $1`, id).
		Scan(&duration, &videoCodec); err != nil || videoCodec == "" {
		return
	}
	if !s.armTrickplay(id, inputPath, duration) && s.debug.Load() && trickplayRefusalLog.allow(id.String()) {
		s.logDebug("trickplay: generation for %s not started, it is switched off, already running, has no known duration, failed recently or the queue is full", id)
	}
}

// Sheets are one-based, and the generation in the query is part of the address, so a client may keep a sheet for good
func (s *Server) getTrickplayImage(c *gin.Context) {
	id, _, ok := s.authorizeTrickplay(c)
	if !ok {
		return
	}
	_, manifest, err := s.trickplaySet(id)
	if err != nil || manifest == nil || c.Query("v") != strconv.FormatInt(manifest.Published, 10) {
		c.Status(http.StatusNotFound)
		return
	}
	name, found := strings.CutSuffix(c.Param("resource"), ".jpg")
	index, err := strconv.Atoi(name)
	path := manifest.SheetPath(s.trickplayBaseDir(), id.String(), index)
	if !found || err != nil || path == "" {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Content-Type", "image/jpeg")
	c.Header("Cache-Control", "private, max-age=31536000, immutable")
	c.File(path)
}
