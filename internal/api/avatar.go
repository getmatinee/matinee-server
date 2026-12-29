// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Profile pictures, one square JPEG per account. Whoever knows the random file name can load one without signing in

package api

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	avatarMax = 10 << 20
	avatarDir = "avatars"
)

var avatarFileShape = regexp.MustCompile(`^[0-9a-f]{32}\.jpg$`)

var avatarUploadLimiter = newRateLimiter(10, time.Minute)

// Decoding one large picture takes several hundred megabytes for a moment, so the uploads of all accounts take turns
var avatarDecoding = make(chan struct{}, 1)

// Nil for an account without a picture, which a client shows by its initials
func avatarURL(file sql.NullString) *string {
	if !avatarFileShape.MatchString(file.String) {
		return nil
	}
	value := "/api/avatars/" + file.String
	return &value
}

func (s *Server) avatarPath(file string) string {
	return filepath.Join(s.config.BrandingPath, avatarDir, file)
}

// The name never repeats, so the answer may be kept by every cache for a year
func (s *Server) serveAvatar(c *gin.Context) {
	file := c.Param("file")
	if !avatarFileShape.MatchString(file) {
		c.Status(http.StatusNotFound)
		return
	}
	full := s.avatarPath(file)
	if info, err := os.Stat(full); err != nil || info.IsDir() {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeFile(c.Writer, c.Request, full)
}

func (s *Server) uploadMeAvatar(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	if !avatarUploadLimiter.allow("avatar:" + userID.String()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many attempts, try again later"})
		return
	}
	upload, err := c.FormFile("image")
	if bodyTooLarge(err) {
		answerBodyTooLarge(c)
		return
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Picture file required"})
		return
	}
	if upload.Size > avatarMax {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Picture file too large, the limit is 10 MB"})
		return
	}
	src, err := upload.Open()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read the upload"})
		return
	}
	defer src.Close()
	data, err := io.ReadAll(io.LimitReader(src, avatarMax+1))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read the upload"})
		return
	}
	select {
	case avatarDecoding <- struct{}{}:
	case <-c.Request.Context().Done():
		return
	}
	picture, err := squareAvatar(data)
	<-avatarDecoding
	switch {
	case errors.Is(err, errAvatarFormat):
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported picture, use a JPEG, PNG or WebP file"})
		return
	case errors.Is(err, errAvatarPixels):
		c.JSON(http.StatusBadRequest, gin.H{"error": "Picture too large, the limit is 40 megapixels and 16384 pixels per side"})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the picture"})
		return
	}

	name := make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the picture"})
		return
	}
	file := hex.EncodeToString(name) + ".jpg"
	dir := filepath.Join(s.config.BrandingPath, avatarDir)
	// The alert names paths and owners for the admin, which an account that only uploads a picture has no business reading
	if err := os.MkdirAll(dir, 0o755); err != nil {
		msg, code, params := fsdiag.WriteAlert("create profile picture directory", dir, err)
		s.alertCoded("error", msg, code, params)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the picture"})
		return
	}
	if err := atomicfile.WriteFile(s.avatarPath(file), picture, 0o644); err != nil {
		msg, code, params := fsdiag.WriteAlert("write profile picture", s.avatarPath(file), err)
		s.alertCoded("error", msg, code, params)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the picture"})
		return
	}
	if err := s.replaceAvatar(userID, file); err != nil {
		_ = os.Remove(s.avatarPath(file))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the picture"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"avatar_url": avatarURL(sql.NullString{String: file, Valid: true})})
}

func (s *Server) deleteMeAvatar(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	if err := s.replaceAvatar(userID, ""); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove the picture"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"avatar_url": nil})
}

func (s *Server) deleteAdminUserAvatar(c *gin.Context) {
	userID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	err = s.replaceAvatar(userID, "")
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove the picture"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"avatar_url": nil})
}

// An empty file removes the picture. The row lock keeps two uploads at once from leaving a file behind
func (s *Server) replaceAvatar(userID uuid.UUID, file string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var previous sql.NullString
	if err := tx.QueryRow(`SELECT avatar_file FROM users WHERE id = $1 `+database.SQLDialect().LockRowClause(), userID).Scan(&previous); err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE users SET avatar_file = NULLIF($2, ''), updated_at = NOW() WHERE id = $1`, userID, file)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return cmp.Or(err, sql.ErrNoRows)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.removeAvatarFile(previous.String)
	return nil
}

func (s *Server) removeAvatarFile(file string) {
	if avatarFileShape.MatchString(file) {
		_ = os.Remove(s.avatarPath(file))
	}
}
