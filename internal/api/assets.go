// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Serves artwork and other assets from the media folders and the metadata cache behind token checks

package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func (s *Server) serveAsset(c *gin.Context) {
	viewer, ok := s.authorizeAssetRequest(c)
	if !ok {
		return
	}
	requested := c.Query("path")
	if strings.TrimSpace(requested) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Path query parameter required"})
		return
	}
	// Media files served from here would skip the library grants and kids mode that the stream routes enforce
	if !isArtworkFile(requested) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Invalid path"})
		return
	}

	base := filepath.Clean(s.config.MediaPath)
	cacheBase := filepath.Clean(s.config.MetadataCachePath)
	cleaned := filepath.Clean(requested)
	if filepath.IsAbs(cleaned) {
		if mediapath.Within(base, cleaned) {
			if rel, err := filepath.Rel(base, cleaned); err == nil {
				cleaned = rel
			}
		} else if mediapath.Within(cacheBase, cleaned) {
			// Stills of extras and seek previews answer only through their own routes, which check the title they belong to
			if mediapath.Within(transcode.ExtraStillDir(cacheBase), cleaned) || mediapath.Within(transcode.TrickplayDir(cacheBase, ""), cleaned) ||
				!s.viewerMaySeeCachedArtwork(viewer, cleaned) {
				c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
				return
			}
			if _, err := os.Stat(cleaned); err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
				return
			}
			s.serveArtwork(c, cleaned)
			return
		} else {
			c.JSON(http.StatusForbidden, gin.H{"error": "Invalid path"})
			return
		}
	}

	full := filepath.Join(base, cleaned)
	full = filepath.Clean(full)
	if !mediapath.Within(base, full) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Invalid path"})
		return
	}

	if !s.viewerMaySeeMediaPath(viewer, full) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}
	if _, err := os.Stat(full); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}

	s.serveArtwork(c, full)
}

// Artwork in a library folder follows that library's grant and kids mode, and only an admin outside kids mode sees the rest of the media root
func (s *Server) viewerMaySeeMediaPath(viewer assetViewer, full string) bool {
	unrestricted := viewer.admin && !viewer.kids
	libraryID, found := s.libraryOfPath(full)
	if !found || unrestricted {
		return unrestricted
	}
	return s.canAccess(viewer.userID, kindLibrary, libraryID, viewer.kids, !viewer.admin, false)
}

func isArtworkFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

func (s *Server) serveArtwork(c *gin.Context, path string) {
	c.Header("Cache-Control", "private, max-age=86400")
	if thumb := s.thumbnailFor(path, c.Query("w")); thumb != "" {
		http.ServeFile(c.Writer, c.Request, thumb)
		return
	}
	http.ServeFile(c.Writer, c.Request, path)
}

func (s *Server) authorizeAssetRequest(c *gin.Context) (assetViewer, bool) {
	// Addresses saved by a page outlive their token, while the header carries the current sign-in
	refusal := "Token required"
	for _, token := range []string{c.Query("token"), authorizationToken(c)} {
		if token == "" {
			continue
		}
		if viewer, ok := s.assetBearerViewer(token); ok {
			return viewer, true
		}
		refusal = "Invalid token"
	}
	c.JSON(http.StatusUnauthorized, gin.H{"error": refusal})
	return assetViewer{}, false
}
