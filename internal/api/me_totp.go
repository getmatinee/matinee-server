// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TOTP two-factor setup, verify and disable for the signed-in user

package api

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"fmt"
	"image/png"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"

	"github.com/getmatinee/matinee-server/internal/secret"
)

// The new secret is stored encrypted with totp_enabled still false pending confirmation
func (s *Server) setupMeTOTP(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var username, emailAddr string
	var enabled bool
	if err := s.db.QueryRow(`SELECT username, email, totp_enabled FROM users WHERE id = $1`, userID).
		Scan(&username, &emailAddr, &enabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load account"})
		return
	}
	if enabled {
		c.JSON(http.StatusConflict, gin.H{"error": "Two-factor authentication is already enabled"})
		return
	}

	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      s.instanceDisplayName(),
		AccountName: emailAddr,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate secret"})
		return
	}

	encrypted, err := secret.Seal(key.Secret(), s.config.JWTSecret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not store secret"})
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET totp_secret = $2, totp_enabled = FALSE, updated_at = NOW() WHERE id = $1`, userID, encrypted); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not store secret"})
		return
	}

	qrDataURL := ""
	if img, err := key.Image(220, 220); err == nil {
		var buf bytes.Buffer
		if png.Encode(&buf, img) == nil {
			qrDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"secret":      key.Secret(),
		"otpauth_url": key.URL(),
		"qr_code":     qrDataURL,
		"issuer":      s.instanceDisplayName(),
		"account":     emailAddr,
	})
}

func (s *Server) verifyMeTOTP(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	if !totpLimiter.allow("totp:" + fmt.Sprint(userID)) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many attempts, try again later"})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Code required"})
		return
	}

	secret, err := s.userTOTPSecret(userID)
	if err != nil || secret == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Two-factor setup has not been started"})
		return
	}
	if !totp.Validate(req.Code, secret) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid code"})
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET totp_enabled = TRUE, updated_at = NOW() WHERE id = $1`, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not enable two-factor"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Two-factor authentication enabled"})
}

// Requires the account password
func (s *Server) disableMeTOTP(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Password required"})
		return
	}
	if !s.answerPasswordCheck(c, s.verifyAccountPassword(userID, req.Password)) {
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET totp_enabled = FALSE, totp_secret = NULL, updated_at = NOW() WHERE id = $1`, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not disable two-factor"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Two-factor authentication disabled"})
}

// Empty string when unset
func (s *Server) userTOTPSecret(userID any) (string, error) {
	var enc sql.NullString
	if err := s.db.QueryRow(`SELECT totp_secret FROM users WHERE id = $1`, userID).Scan(&enc); err != nil {
		return "", err
	}
	if !enc.Valid || enc.String == "" {
		return "", nil
	}
	return secret.Open(enc.String, s.config.JWTSecret)
}
