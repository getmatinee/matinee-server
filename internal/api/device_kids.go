// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Kids-mode identity and state, kept per device and account so one account's lock never reaches another account on a shared device

package api

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Prefixes keep header installation ids and device-token ids from colliding
const (
	webDevicePrefix   = "web:"
	tokenDevicePrefix = "dev:"
	deviceHeader      = "X-Matinee-Device"
)

// Anything but a UUID yields no device id, which keeps the request out of kids mode
func webDeviceID(c *gin.Context) (string, bool) {
	raw := c.GetHeader(deviceHeader)
	if raw == "" {
		return "", false
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return "", false
	}
	return webDevicePrefix + id.String(), true
}

// Empty for web clients that send no device header
func requestDeviceID(c *gin.Context) (string, bool) {
	raw, ok := c.Get("device_id")
	if !ok {
		return "", false
	}
	id, ok := raw.(string)
	return id, ok && id != ""
}

// Resolved once during authentication and cached on the context
func requestKidsModeActive(c *gin.Context) bool {
	active, _ := c.Get("kids_mode_active")
	on, _ := active.(bool)
	return on
}

func (s *Server) deviceKidsModeActive(deviceID string, userID uuid.UUID) bool {
	var active bool
	if err := s.db.QueryRow(
		`SELECT active FROM device_kids_mode WHERE device_id = $1 AND user_id = $2`, deviceID, userID,
	).Scan(&active); err != nil {
		return false
	}
	return active
}

// Also drops the device's cached stream authorizations, so a mode flip reaches in-flight playback at once
func (s *Server) setDeviceKidsMode(deviceID string, userID uuid.UUID, active bool) error {
	_, err := s.db.Exec(`
		INSERT INTO device_kids_mode (device_id, user_id, active, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (device_id, user_id) DO UPDATE SET active = EXCLUDED.active, updated_at = NOW()
	`, deviceID, userID, active)
	if err != nil {
		return err
	}
	s.streamAuthMu.Lock()
	for key := range s.streamAuth {
		if strings.HasSuffix(key, "|"+deviceID) {
			delete(s.streamAuth, key)
		}
	}
	s.streamAuthMu.Unlock()
	return nil
}
