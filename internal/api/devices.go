// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Device tokens, long-lived revocable credentials for the native apps with an "mtk_" prefix, stored only as SHA-256 hashes

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/getmatinee/matinee-server/internal/randtoken"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const deviceTokenPrefix = "mtk_"

func sha256Hex(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) authenticateDeviceToken(c *gin.Context, token string) bool {
	var tokenID, userID, username, tokenName, deviceID string
	var isAdmin, locked, kidsActive bool
	err := s.db.QueryRow(`
		SELECT dt.id, dt.name, u.id, u.username, u.is_admin, u.locked, dt.device_id,
		       COALESCE(dkm.active, FALSE)
		FROM device_tokens dt
		JOIN users u ON u.id = dt.user_id
		LEFT JOIN device_kids_mode dkm ON dkm.user_id = dt.user_id AND dkm.device_id = CASE WHEN dt.device_id <> '' THEN dt.device_id ELSE ($2 || CAST(dt.id AS TEXT)) END
		WHERE dt.token_hash = $1
	`, sha256Hex(token), tokenDevicePrefix).Scan(&tokenID, &tokenName, &userID, &username, &isAdmin, &locked, &deviceID, &kidsActive)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		c.Abort()
		return false
	}
	if locked {
		c.JSON(http.StatusForbidden, gin.H{"error": "Account is locked"})
		c.Abort()
		return false
	}

	// Native clients authenticate on every call, so an unthrottled usage stamp would write once per request
	if s.deviceSeenDue(deviceTokenSeenKey + tokenID) {
		clientIP := c.ClientIP()
		s.startBackground(func() {
			_, _ = s.db.ExecContext(s.bgCtx(), `UPDATE device_tokens SET last_used_at = NOW(), last_ip = $2 WHERE id = $1`, tokenID, clientIP)
		})
	}

	c.Set("user_id", userID)
	c.Set("username", username)
	c.Set("is_admin", isAdmin)
	if deviceID == "" {
		deviceID = tokenDevicePrefix + tokenID
	}
	c.Set("device_token_id", tokenID)
	c.Set("device_id", deviceID)
	c.Set("kids_mode_active", kidsActive)
	if parsedUserID, err := uuid.Parse(userID); err == nil {
		s.recordDevice(c, parsedUserID, deviceIdentity{Name: tokenName})
	}
	return true
}

func (s *Server) listMyDevices(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	rows, err := s.db.Query(`
		SELECT dt.id, dt.name, dt.created_at, dt.last_used_at, dt.last_ip, d.last_seen_at,
		       COALESCE(d.name, ''), COALESCE(d.platform, ''), COALESCE(d.form_factor, ''),
		       COALESCE(d.model, ''), COALESCE(d.os_version, ''), COALESCE(d.app_version, ''),
		       COALESCE(d.user_agent, '')
		FROM device_tokens dt
		LEFT JOIN devices d ON d.device_id = dt.device_id AND dt.device_id <> ''
		WHERE dt.user_id = $1 ORDER BY dt.created_at DESC
	`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list devices"})
		return
	}
	defer rows.Close()

	type deviceEntry struct {
		ID         string     `json:"id"`
		Name       string     `json:"name"`
		Label      string     `json:"label"`
		Detail     string     `json:"detail,omitempty"`
		FormFactor string     `json:"form_factor,omitempty"`
		CreatedAt  time.Time  `json:"created_at"`
		LastUsedAt *time.Time `json:"last_used_at"`
		LastSeenAt *time.Time `json:"last_seen_at"`
		IP         *string    `json:"ip,omitempty"`
	}
	showIP := s.debug.Load()
	devices := []deviceEntry{}
	for rows.Next() {
		var d deviceEntry
		var identity deviceIdentity
		if err := rows.Scan(&d.ID, &d.Name, &d.CreatedAt, &d.LastUsedAt, &d.IP, &d.LastSeenAt,
			&identity.Name, &identity.Platform, &identity.FormFactor, &identity.Model,
			&identity.OSVersion, &identity.AppVersion, &identity.UserAgent); err != nil {
			s.logDebug("devices: skipped a row that failed to scan: %v", err)
			continue
		}
		// The pairing name is what the person recognizes, so it wins over what the device calls itself
		if d.Name != "" {
			identity.Name = d.Name
		}
		described := describeDevice(identity)
		d.Label, d.Detail, d.FormFactor = described.Label, described.Detail, described.FormFactor
		if !showIP {
			d.IP = nil
		}
		devices = append(devices, d)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list devices"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"devices": devices})
}

// Stores only the hash, the plaintext goes back to the caller exactly once
func mintDeviceToken(ctx context.Context, db rowQueryer, userID uuid.UUID, name, ip, deviceID string) (id, token string, err error) {
	token = randtoken.New(deviceTokenPrefix)
	err = db.QueryRowContext(ctx, `INSERT INTO device_tokens (user_id, name, token_hash, last_ip, device_id)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, userID, name, sha256Hex(token), ip, deviceID).Scan(&id)
	return id, token, err
}

func (s *Server) createMyDevice(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var payload deviceIdentity
	err := c.ShouldBindJSON(&payload)
	if payload.Name = trimTo(payload.Name, 200); err != nil || payload.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Device name required"})
		return
	}

	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create device token"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session expired, sign in again"})
		return
	}
	installation, _ := requestDeviceID(c)
	id, token, err := mintDeviceToken(c.Request.Context(), tx, userID, payload.Name, c.ClientIP(), installation)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create device token"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create device token"})
		return
	}
	s.storeDeviceIdentity(c, userID, payload)

	c.JSON(http.StatusCreated, gin.H{"id": id, "name": payload.Name, "token": token})
}

// Sent once per app start, and an empty field leaves the stored one alone
func (s *Server) putMyDevice(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var payload deviceIdentity
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if !s.storeDeviceIdentity(c, userID, payload) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Device id required"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) deleteMyDevice(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	deviceID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid device id"})
		return
	}
	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not revoke device token"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session expired, sign in again"})
		return
	}
	res, err := tx.Exec(`DELETE FROM device_tokens WHERE id = $1 AND user_id = $2`, deviceID, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not revoke device token"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Device not found"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not revoke device token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "revoked"})
}
