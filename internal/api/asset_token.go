// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Short-lived asset tokens, so an image or trickplay URL that leaks cannot open the account

package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	tokenPurposeAsset  = "asset"
	tokenPurposeStream = "stream"
	tokenPurposeFile   = "file"
	assetTokenLifetime = 12 * time.Hour
	// Images arrive by the hundred, so a credential is looked up once in this window and a revocation lands within it
	assetViewerTTL = 30 * time.Second
)

// The credential ids tie the token to the session or device token it came from, so it dies with that credential
type assetTokenClaims struct {
	UserID        string `json:"user_id"`
	Purpose       string `json:"purpose"`
	AuthSessionID string `json:"auth_session_id,omitempty"`
	DeviceTokenID string `json:"device_token_id,omitempty"`
	DeviceID      string `json:"device_id,omitempty"`
	jwt.RegisteredClaims
}

type assetViewer struct {
	userID uuid.UUID
	admin  bool
	kids   bool
}

type assetViewerEntry struct {
	viewer assetViewer
	at     time.Time
}

func (s *Server) issueAssetToken(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		return
	}
	expiresAt := time.Now().Add(assetTokenLifetime)
	claims := assetTokenClaims{
		UserID:        userID.String(),
		Purpose:       tokenPurposeAsset,
		AuthSessionID: c.GetString("session_id"),
		DeviceTokenID: c.GetString("device_token_id"),
		DeviceID:      c.GetString("device_id"),
		ExpiresAt:     jwt.NewNumericDate(expiresAt),
		IssuedAt:      jwt.NewNumericDate(time.Now()),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.config.JWTSecret))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not sign token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": token, "expires_at": expiresAt})
}

// Only an asset JWT whose session or device token is still live and whose account is not locked
func (s *Server) assetTokenViewer(token string) (assetViewer, bool) {
	claims := &assetTokenClaims{}
	if !s.parseJWT(token, claims) || claims.Purpose != tokenPurposeAsset {
		return assetViewer{}, false
	}
	userID, err := uuid.Parse(claims.UserID)
	if err != nil || !s.credentialLive(claims.UserID, claims.AuthSessionID, claims.DeviceTokenID) {
		return assetViewer{}, false
	}
	viewer := assetViewer{userID: userID}
	if err := s.db.QueryRow(`SELECT is_admin FROM users WHERE id = $1`, userID).Scan(&viewer.admin); err != nil {
		return assetViewer{}, false
	}
	if claims.DeviceID != "" {
		viewer.kids = s.deviceKidsModeActive(claims.DeviceID, userID)
	}
	return viewer, true
}

func (s *Server) deviceTokenViewer(token string) (assetViewer, bool) {
	var viewer assetViewer
	err := s.db.QueryRow(`
		SELECT u.id, u.is_admin, COALESCE(dkm.active, FALSE)
		FROM device_tokens dt
		JOIN users u ON u.id = dt.user_id
		LEFT JOIN device_kids_mode dkm ON dkm.user_id = dt.user_id AND dkm.device_id = CASE WHEN dt.device_id <> '' THEN dt.device_id ELSE ($2 || CAST(dt.id AS TEXT)) END
		WHERE dt.token_hash = $1 AND NOT u.locked
	`, sha256Hex(token), tokenDevicePrefix).Scan(&viewer.userID, &viewer.admin, &viewer.kids)
	return viewer, err == nil
}

// Takes an asset token or a device token and remembers an accepted one for assetViewerTTL, so a stream of made-up tokens never fills the cache
func (s *Server) assetBearerViewer(token string) (assetViewer, bool) {
	key := sha256Hex(token)
	now := time.Now()
	s.assetViewersMu.Lock()
	if e, ok := s.assetViewers[key]; ok && now.Sub(e.at) < assetViewerTTL {
		s.assetViewersMu.Unlock()
		return e.viewer, true
	}
	s.assetViewersMu.Unlock()

	var viewer assetViewer
	var ok bool
	if strings.HasPrefix(token, deviceTokenPrefix) {
		viewer, ok = s.deviceTokenViewer(token)
	} else {
		viewer, ok = s.assetTokenViewer(token)
	}

	if !ok {
		return viewer, false
	}
	s.assetViewersMu.Lock()
	if s.assetViewers == nil {
		s.assetViewers = map[string]assetViewerEntry{}
	}
	if now.Sub(s.assetViewersSwept) >= assetViewerTTL {
		for k, e := range s.assetViewers {
			if now.Sub(e.at) >= assetViewerTTL {
				delete(s.assetViewers, k)
			}
		}
		s.assetViewersSwept = now
	}
	s.assetViewers[key] = assetViewerEntry{viewer: viewer, at: now}
	s.assetViewersMu.Unlock()
	return viewer, true
}
