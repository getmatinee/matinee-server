// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The profile PIN that locks an account on a device several accounts share, and the check the apps run before they switch to one

package api

import (
	"database/sql"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
)

type profilePinRequest struct {
	Pin      string `json:"pin"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

// The same proof the account settings ask before a password change, plus the second factor when it is on. Writes the refusal itself
func (s *Server) proveAccountOwner(c *gin.Context, userID uuid.UUID, password, totpCode string) bool {
	if password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Password required"})
		return false
	}
	if !s.answerPasswordCheck(c, s.verifyAccountPassword(userID, password)) {
		return false
	}
	var totpEnabled bool
	if err := s.db.QueryRow(`SELECT totp_enabled FROM users WHERE id = $1`, userID).Scan(&totpEnabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load user"})
		return false
	}
	if !totpEnabled {
		return true
	}
	if totpCode == "" {
		jsonError(c, http.StatusUnauthorized, ErrInvalidAuthCode, "Authentication code required", gin.H{"two_factor_required": true})
		return false
	}
	if !totpLimiter.allow("profile-pin-totp:" + userID.String()) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many authentication attempts, try again later", gin.H{"two_factor_required": true})
		return false
	}
	secret, err := s.userTOTPSecret(userID)
	if err != nil || secret == "" || !totp.Validate(totpCode, secret) {
		jsonError(c, http.StatusUnauthorized, ErrInvalidAuthCode, "Invalid authentication code", gin.H{"two_factor_required": true})
		return false
	}
	return true
}

func (s *Server) putProfilePIN(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req profilePinRequest
	if !bindJSON(c, &req) {
		return
	}
	if !householdPINPattern.MatchString(req.Pin) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Pin must be 4-6 digits"})
		return
	}
	if !s.proveAccountOwner(c, userID, req.Password, req.TOTPCode) {
		return
	}
	hash, ok := hashHouseholdPIN(c, req.Pin)
	if !ok {
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET profile_pin_hash = $2, updated_at = NOW() WHERE id = $1`, userID, hash); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the profile PIN"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"profile_pin_set": true})
}

func (s *Server) deleteProfilePIN(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req profilePinRequest
	if !bindJSON(c, &req) {
		return
	}
	if !s.proveAccountOwner(c, userID, req.Password, req.TOTPCode) {
		return
	}
	if _, err := s.db.Exec(`UPDATE users SET profile_pin_hash = NULL, updated_at = NOW() WHERE id = $1`, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove the profile PIN"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"profile_pin_set": false})
}

// An account whose kids mode is on here, and whose exit PIN therefore also opens the target
type kidsSource struct {
	userID  uuid.UUID
	pinHash *string
}

// Without fromToken every account in kids mode on this device counts, so restarting the app is no way out of it
func (s *Server) kidsSources(deviceID, fromToken string, target uuid.UUID) ([]kidsSource, error) {
	query := `
		SELECT u.id, u.kids_pin_hash
		FROM device_kids_mode dkm
		JOIN users u ON u.id = dkm.user_id
		WHERE dkm.device_id = $1 AND dkm.active AND dkm.user_id <> $2`
	args := []any{deviceID, target}
	if fromToken != "" {
		var source uuid.UUID
		err := s.db.QueryRow(`
			SELECT user_id FROM device_tokens
			WHERE token_hash = $1 AND (device_id = $2 OR $2 = ($3 || CAST(id AS TEXT)))
		`, sha256Hex(fromToken), deviceID, tokenDevicePrefix).Scan(&source)
		switch {
		case err == nil:
			if source == target {
				return nil, nil
			}
			query += ` AND dkm.user_id = $3`
			args = append(args, source)
		case err != sql.ErrNoRows:
			return nil, err
		}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []kidsSource
	for rows.Next() {
		var source kidsSource
		if err := rows.Scan(&source.userID, &source.pinHash); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}

// Called with the target account's own token before an app shows that account. A household lock, since the token is already on the device
func (s *Server) unlockProfile(c *gin.Context) {
	target, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	deviceID, ok := requestDeviceID(c)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown_device"})
		return
	}
	var req struct {
		Pin       string `json:"pin"`
		FromToken string `json:"from_token"`
	}
	if !bindJSON(c, &req) {
		return
	}
	targetKids := requestKidsModeActive(c)
	// Entering an account that is in kids mode on this device opens nothing a child may not see
	if targetKids {
		c.JSON(http.StatusOK, gin.H{"status": "unlocked", "kids_mode_active": true})
		return
	}
	var profileHash *string
	if err := s.db.QueryRow(`SELECT profile_pin_hash FROM users WHERE id = $1`, target).Scan(&profileHash); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load user"})
		return
	}
	sources, err := s.kidsSources(deviceID, req.FromToken, target)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check the device"})
		return
	}
	profileLocked := profileHash != nil && *profileHash != ""
	if !profileLocked && len(sources) == 0 {
		c.JSON(http.StatusOK, gin.H{"status": "unlocked", "kids_mode_active": false})
		return
	}
	accepts := []string{}
	if profileLocked {
		accepts = append(accepts, "profile_pin")
	}
	if len(sources) > 0 {
		accepts = append(accepts, "kids_exit_pin")
	}
	if req.Pin == "" {
		jsonError(c, http.StatusUnauthorized, ErrProfilePINRequired, "PIN required", gin.H{"accepts": accepts})
		return
	}
	if pinAddressLocked(c) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	tried := false
	if profileLocked && !pinFailures.exhausted(profilePinKey(target)) {
		tried = true
		if householdPINMatches(profileHash, req.Pin) {
			c.JSON(http.StatusOK, gin.H{"status": "unlocked", "kids_mode_active": false})
			return
		}
	}
	for _, source := range sources {
		if pinFailures.exhausted(kidsPinKey(source.userID)) {
			continue
		}
		tried = true
		if householdPINMatches(source.pinHash, req.Pin) {
			c.JSON(http.StatusOK, gin.H{"status": "unlocked", "kids_mode_active": false})
			return
		}
	}
	if !tried {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	countPINAddressFailure(c)
	if profileLocked {
		pinFailures.allow(profilePinKey(target))
	}
	for _, source := range sources {
		pinFailures.allow(kidsPinKey(source.userID))
	}
	jsonError(c, http.StatusUnauthorized, ErrProfileWrongPIN, "Wrong PIN", gin.H{"accepts": accepts})
}
