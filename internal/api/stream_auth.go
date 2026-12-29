// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Re-checks 6 hour stream tokens at most once per TTL per user, file and device, so locks and kids mode stop playback sooner

package api

import (
	"time"

	"github.com/google/uuid"
)

const streamAuthTTL = 5 * time.Minute

type streamAuthEntry struct {
	ok bool
	at time.Time
}

func (s *Server) streamAccessStillValid(claims *streamTokenClaims) bool {
	if !s.credentialLive(claims.UserID, claims.AuthSessionID, claims.DeviceTokenID) {
		return false
	}
	key := claims.UserID + "|" + claims.FileID + "|" + claims.AuthSessionID + "|" + claims.DeviceTokenID + "|" + claims.DeviceID
	now := time.Now()

	s.streamAuthMu.Lock()
	if e, ok := s.streamAuth[key]; ok && now.Sub(e.at) < streamAuthTTL {
		s.streamAuthMu.Unlock()
		return e.ok
	}
	for k, e := range s.streamAuth {
		if now.Sub(e.at) > time.Hour {
			delete(s.streamAuth, k)
		}
	}
	s.streamAuthMu.Unlock()

	ok := s.checkStreamAccess(claims)

	s.streamAuthMu.Lock()
	s.streamAuth[key] = streamAuthEntry{ok: ok, at: now}
	s.streamAuthMu.Unlock()
	return ok
}

// Uncached, so ending the session, revoking the device token or locking the user stops a scoped token, and the segments already flowing
func (s *Server) credentialLive(userID, authSessionID, deviceTokenID string) bool {
	var live bool
	var err error
	switch {
	case authSessionID != "":
		err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth_sessions a JOIN users u ON u.id = a.user_id
			WHERE a.id = $1 AND a.user_id = $2 AND a.expires_at > $3 AND NOT u.locked)`, authSessionID, userID, time.Now()).Scan(&live)
	case deviceTokenID != "":
		err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM device_tokens d JOIN users u ON u.id = d.user_id
			WHERE d.id = $1 AND d.user_id = $2 AND NOT u.locked)`, deviceTokenID, userID).Scan(&live)
	default:
		return false
	}
	return err == nil && live
}

// Non-admins need a live library grant, and the device's kids mode applies to all
func (s *Server) checkStreamAccess(claims *streamTokenClaims) bool {
	userID, err := uuid.Parse(claims.UserID)
	if err != nil {
		return false
	}
	fileID, err := uuid.Parse(claims.FileID)
	if err != nil {
		return false
	}
	var isAdmin bool
	if err := s.db.QueryRow(`SELECT is_admin FROM users WHERE id = $1`, userID).Scan(&isAdmin); err != nil {
		return false
	}
	active := false
	if claims.DeviceID != "" {
		active = s.deviceKidsModeActive(claims.DeviceID, userID)
	}
	return s.canAccess(userID, kindMediaFile, fileID, active, !isAdmin, true)
}
