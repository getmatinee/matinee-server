// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Password reset by email with a single-use link, which also sets the first password of an account an admin created

package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/email"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/randtoken"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	passwordResetLifetime = time.Hour
	welcomeLinkLifetime   = 7 * 24 * time.Hour
)

var errNoPublicWebURL = errors.New("no public web URL is configured")

// Three links per account and quarter hour, so a stranger cannot flood a mailbox
var passwordResetLimiter = newRateLimiter(3, 15*time.Minute)

func (s *Server) passwordResetAvailable() bool {
	return s.mailConfigured() && s.publicWebBase() != ""
}

// Minting a link forgets any link still open, so only the newest mail works
func (s *Server) issuePasswordLink(userID uuid.UUID, lifetime time.Duration) (string, error) {
	base := s.publicWebBase()
	if base == "" {
		return "", errNoPublicWebURL
	}
	plain := randtoken.New("")
	_, _ = s.db.Exec(`DELETE FROM password_resets WHERE user_id = $1 AND used_at IS NULL`, userID)
	if _, err := s.db.Exec(`
		INSERT INTO password_resets (user_id, token_hash, expires_at) VALUES ($1, $2, $3)
	`, userID, sha256Hex(plain), time.Now().Add(lifetime)); err != nil {
		return "", err
	}
	return base + "/reset-password?token=" + plain, nil
}

// Answers the same way whether or not the identifier names an account, so no address is confirmed
func (s *Server) requestPasswordReset(c *gin.Context) {
	if !loginLimiter.allow("reset:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var req struct {
		Identifier string `json:"identifier"`
	}
	if !bindJSON(c, &req) {
		return
	}
	identifier := strings.TrimSpace(req.Identifier)
	if identifier == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter your username or email"})
		return
	}
	if !s.passwordResetAvailable() {
		jsonError(c, http.StatusServiceUnavailable, ErrMailNotConfigured, "Password reset by email is not available on this server")
		return
	}
	if plugins.SSOActive() {
		jsonError(c, http.StatusForbidden, ErrSSOLocked, "Password reset is switched off while single sign-on is active")
		return
	}

	var userID uuid.UUID
	var emailAddr, authProvider string
	var locked bool
	err := s.db.QueryRow(`
		SELECT id, email, locked, COALESCE(auth_provider, '') FROM users
		WHERE LOWER(username) = LOWER($1) OR LOWER(email) = LOWER($1)
		LIMIT 1
	`, identifier).Scan(&userID, &emailAddr, &locked, &authProvider)
	if err != nil && err != sql.ErrNoRows {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if err == nil && !locked && authProvider == "" && passwordResetLimiter.allow("reset:"+userID.String()) {
		link, err := s.issuePasswordLink(userID, passwordResetLifetime)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create the reset link"})
			return
		}
		msg := email.PasswordReset(s.userMailLanguage(userID), s.instanceDisplayName(), link)
		if err := s.queueMail(emailAddr, msg); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue the reset email"})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "sent"})
}

// Consuming the link also ends every web session of the account
func (s *Server) completePasswordReset(c *gin.Context) {
	if !loginLimiter.allow("reset-complete:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if !passwordAcceptable(c, req.Password) {
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		jsonError(c, http.StatusUnauthorized, ErrResetLinkInvalid, "This link is invalid or has expired")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}
	ctx := c.Request.Context()
	tx, err := accountTransaction(ctx, s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update password"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	var userID uuid.UUID
	err = tx.QueryRowContext(ctx, `UPDATE password_resets SET used_at = $2
		WHERE token_hash = $1 AND used_at IS NULL AND expires_at > $2 RETURNING user_id`, sha256Hex(token), time.Now()).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		jsonError(c, http.StatusUnauthorized, ErrResetLinkInvalid, "This link is invalid or has expired")
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update password"})
		return
	}
	var provider string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(auth_provider, '') FROM users WHERE id = $1`, userID).Scan(&provider); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not load user"})
		return
	}
	if provider != "" {
		jsonError(c, http.StatusForbidden, ErrDirectoryAccount, "This account signs in through the directory")
		return
	}
	if _, err := replaceSignIn(ctx, tx, userID, `UPDATE users SET password_hash = $2, updated_at = NOW() WHERE id = $1`, string(hash)); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update password"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update password"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "updated"})
}
