// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Device registry that names the id playback rows carry, so the admin panel can say where a stream plays

package api

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// One write per device per interval keeps the registry off the hot path
const deviceSeenInterval = 15 * time.Minute

// Separates device-token stamps from the registry stamps of the same device in the throttle map
const deviceTokenSeenKey = "token:"

// Clients can mint device ids at will, so the map empties past anything a household produces
const deviceSeenMapLimit = 5000

func (s *Server) deviceSeenDue(deviceID string) bool {
	now := time.Now()
	s.deviceSeenMu.Lock()
	defer s.deviceSeenMu.Unlock()
	if s.deviceSeen == nil || len(s.deviceSeen) > deviceSeenMapLimit {
		s.deviceSeen = map[string]time.Time{}
	}
	if seen, ok := s.deviceSeen[deviceID]; ok && now.Sub(seen) < deviceSeenInterval {
		return false
	}
	s.deviceSeen[deviceID] = now
	return true
}

// Throttled and off the request goroutine. Sign-in runs before the auth middleware, so the header is read directly
func (s *Server) recordDevice(c *gin.Context, userID uuid.UUID, identity deviceIdentity) {
	if deviceID, ok := requestedDevice(c); ok && s.deviceSeenDue(deviceID) {
		s.writeDevice(c, deviceID, userID, identity)
	}
}

// Unthrottled, since the throttle in recordDevice would drop the one write that carries the facts. False when the request names no device
func (s *Server) storeDeviceIdentity(c *gin.Context, userID uuid.UUID, identity deviceIdentity) bool {
	deviceID, ok := requestedDevice(c)
	if ok {
		s.writeDevice(c, deviceID, userID, identity)
	}
	return ok
}

func requestedDevice(c *gin.Context) (string, bool) {
	if deviceID, ok := requestDeviceID(c); ok {
		return deviceID, true
	}
	return webDeviceID(c)
}

func (s *Server) writeDevice(c *gin.Context, deviceID string, userID uuid.UUID, identity deviceIdentity) {
	identity.UserAgent = c.GetHeader("User-Agent")
	s.startBackground(func() {
		if err := s.upsertDevice(deviceID, userID, identity); err != nil {
			s.logDebug("device registry write failed: %v", err)
		}
	})
}

// Empty fields never win, since a browser session brings no name and must not clear what the app stored
func (s *Server) upsertDevice(deviceID string, userID uuid.UUID, identity deviceIdentity) error {
	_, err := s.db.ExecContext(s.bgCtx(), `
		INSERT INTO devices (device_id, user_id, name, platform, form_factor, model, os_version, app_version, user_agent, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW())
		ON CONFLICT (device_id) DO UPDATE SET
			user_id = EXCLUDED.user_id,
			name = CASE WHEN EXCLUDED.name <> '' THEN EXCLUDED.name ELSE devices.name END,
			platform = CASE WHEN EXCLUDED.platform <> '' THEN EXCLUDED.platform ELSE devices.platform END,
			form_factor = CASE WHEN EXCLUDED.form_factor <> '' THEN EXCLUDED.form_factor ELSE devices.form_factor END,
			model = CASE WHEN EXCLUDED.model <> '' THEN EXCLUDED.model ELSE devices.model END,
			os_version = CASE WHEN EXCLUDED.os_version <> '' THEN EXCLUDED.os_version ELSE devices.os_version END,
			app_version = CASE WHEN EXCLUDED.app_version <> '' THEN EXCLUDED.app_version ELSE devices.app_version END,
			user_agent = CASE WHEN EXCLUDED.user_agent <> '' THEN EXCLUDED.user_agent ELSE devices.user_agent END,
			last_seen_at = NOW()
	`, deviceID, userID, trimTo(identity.Name, 200), trimTo(identity.Platform, 50), trimTo(identity.FormFactor, 16),
		trimTo(identity.Model, 100), trimTo(identity.OSVersion, 40), trimTo(identity.AppVersion, 40), trimTo(identity.UserAgent, 255))
	return err
}

// Keeps a reported field inside its column and valid text, since nothing but the client decides what it sends
func trimTo(value string, limit int) string {
	value = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(value, ""), "\x00", ""))
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return strings.TrimSpace(value[:limit])
}
