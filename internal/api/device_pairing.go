// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Gives a TV its own token once a signed-in app approves the code the TV asked for, so no password and no token cross the home network

package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const devicePairingLifetime = 2 * time.Minute
const devicePairingLimit = 128
const devicePairingsPerClient = 10

var devicePairingLimiter = newRateLimiter(10, time.Minute)

// Redeeming claims an approved entry for one request, so the store lock never waits on the database
type devicePairing struct {
	Code          string
	Client        string
	DeviceID      string
	Identity      deviceIdentity
	ExpiresAt     time.Time
	Authorization string
	Redeeming     bool
}

type devicePairingStore struct {
	mu      sync.Mutex
	pending map[string]*devicePairing
}

var pairingSeparators = strings.NewReplacer("-", "", " ", "")

func normalizedPairingCode(code string) string {
	return strings.ToUpper(pairingSeparators.Replace(strings.TrimSpace(code)))
}

func (p *devicePairingStore) prune(now time.Time) {
	for key, entry := range p.pending {
		if !now.Before(entry.ExpiresAt) {
			delete(p.pending, key)
		}
	}
}

func (p *devicePairingStore) byCode(code string) *devicePairing {
	code = normalizedPairingCode(code)
	for _, entry := range p.pending {
		if normalizedPairingCode(entry.Code) == code {
			return entry
		}
	}
	return nil
}

func pairingExpired(c *gin.Context) {
	c.JSON(http.StatusBadRequest, gin.H{"code": "pairing.expired", "error": "This pairing code is invalid or has expired"})
}

func (s *Server) startDevicePairing(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !devicePairingLimiter.allow("start:" + clientKey(c)) {
		c.JSON(http.StatusTooManyRequests, gin.H{"code": "pairing.slowDown", "error": "Too many attempts, try again later"})
		return
	}
	deviceID, ok := webDeviceID(c)
	var identity deviceIdentity
	if !ok || c.ShouldBindJSON(&identity) != nil || strings.TrimSpace(identity.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Device identity required"})
		return
	}
	identity.Name = trimTo(identity.Name, 200)
	identity.Platform = trimTo(identity.Platform, 50)
	identity.FormFactor = trimTo(identity.FormFactor, 16)
	identity.Model = trimTo(identity.Model, 100)
	identity.OSVersion = trimTo(identity.OSVersion, 40)
	identity.AppVersion = trimTo(identity.AppVersion, 40)
	identity.UserAgent = trimTo(c.GetHeader("User-Agent"), 255)
	secret, code, ok := s.devicePairings.start(clientKey(c), deviceID, identity)
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not start pairing, try again later"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"device_code": secret, "user_code": code, "expires_in": int(devicePairingLifetime.Seconds()), "interval": 1})
}

// Drops the oldest unapproved code of the client at its cap, or of the busiest client once the pool is full, false when nothing may go
func (p *devicePairingStore) makeRoom(client string) bool {
	held := map[string]int{}
	for _, entry := range p.pending {
		held[entry.Client]++
	}
	capped := held[client] >= devicePairingsPerClient
	if !capped && len(p.pending) < devicePairingLimit {
		return true
	}
	var victim string
	for key, entry := range p.pending {
		if entry.Authorization != "" || capped && entry.Client != client {
			continue
		}
		if victim != "" {
			best := p.pending[victim]
			if held[entry.Client] < held[best.Client] || held[entry.Client] == held[best.Client] && !entry.ExpiresAt.Before(best.ExpiresAt) {
				continue
			}
		}
		victim = key
	}
	delete(p.pending, victim)
	return victim != ""
}

// Hold the store only while reserving a code, never while writing an HTTP response
func (p *devicePairingStore) start(client, deviceID string, identity deviceIdentity) (string, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune(time.Now())
	if !p.makeRoom(client) {
		return "", "", false
	}
	for {
		raw := make([]byte, 40)
		if _, err := rand.Read(raw); err != nil {
			return "", "", false
		}
		secret := base64.RawURLEncoding.EncodeToString(raw[:32])
		const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
		for i := 32; i < len(raw); i++ {
			raw[i] = alphabet[int(raw[i])%len(alphabet)]
		}
		code := string(raw[32:36]) + "-" + string(raw[36:])
		if p.byCode(code) != nil {
			continue
		}
		if p.pending == nil {
			p.pending = make(map[string]*devicePairing)
		}
		p.pending[sha256Hex(secret)] = &devicePairing{Code: code, Client: client, DeviceID: deviceID, Identity: identity, ExpiresAt: time.Now().Add(devicePairingLifetime)}

		return secret, code, true
	}
}

func (s *Server) approveDevicePairing(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !devicePairingLimiter.allow("approve:" + clientKey(c)) {
		c.JSON(http.StatusTooManyRequests, gin.H{"code": "pairing.slowDown", "error": "Too many attempts, try again later"})
		return
	}
	name, status := s.devicePairings.approve(c.Param("code"), c.GetHeader("Authorization"))
	switch status {
	case http.StatusBadRequest:
		pairingExpired(c)
	case http.StatusConflict:
		c.JSON(http.StatusConflict, gin.H{"code": "pairing.claimed", "error": "This pairing code has already been approved"})
	default:
		c.JSON(http.StatusOK, gin.H{"status": "approved", "device_name": name})
	}
}

// Answers the name of the TV, 400 for an unknown or expired code and 409 for one that is already approved
func (p *devicePairingStore) approve(code, authorization string) (string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune(time.Now())
	entry := p.byCode(code)
	if entry == nil {
		return "", http.StatusBadRequest
	}
	if entry.Authorization != "" {
		return "", http.StatusConflict
	}
	entry.Authorization = authorization
	return entry.Identity.Name, http.StatusOK
}

func (s *Server) redeemDevicePairing(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var body struct {
		DeviceCode string `json:"device_code"`
	}
	deviceID, ok := webDeviceID(c)
	if !ok || c.ShouldBindJSON(&body) != nil || body.DeviceCode == "" {
		pairingExpired(c)
		return
	}
	key := sha256Hex(body.DeviceCode)
	entry, status := s.devicePairings.claim(key, deviceID)
	switch status {
	case http.StatusBadRequest:
		pairingExpired(c)
		return
	case http.StatusAccepted:
		c.JSON(http.StatusAccepted, gin.H{"status": "pending"})
		return
	}
	id, token, userID, consumed := s.mintPairedDeviceToken(c, entry)
	s.devicePairings.release(key, entry, consumed)
	if token == "" {
		return
	}
	s.startBackground(func() {
		if err := s.upsertDevice(entry.DeviceID, userID, entry.Identity); err != nil {
			s.logDebug("paired device identity write failed: %v", err)
		}
	})
	c.JSON(http.StatusOK, gin.H{"id": id, "token": token, "user": gin.H{"id": userID, "username": c.GetString("username")}})
}

// Answers 400 for an unknown or foreign code and 202 while it awaits approval or another request is redeeming it
func (p *devicePairingStore) claim(key, deviceID string) (devicePairing, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune(time.Now())
	entry := p.pending[key]
	if entry == nil || entry.DeviceID != deviceID {
		return devicePairing{}, http.StatusBadRequest
	}
	if entry.Authorization == "" || entry.Redeeming {
		return devicePairing{}, http.StatusAccepted
	}
	entry.Redeeming = true
	return *entry, http.StatusOK
}

func (p *devicePairingStore) release(key string, claimed devicePairing, consumed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.pending[key]
	if entry == nil || entry.Code != claimed.Code {
		return
	}
	if consumed {
		delete(p.pending, key)
		return
	}
	entry.Redeeming = false
}

// Writes every refusal itself. consumed is true once the code must not be redeemed again
func (s *Server) mintPairedDeviceToken(c *gin.Context, entry devicePairing) (id, token string, userID uuid.UUID, consumed bool) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	tx, err := accountTransaction(ctx, s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create device token"})
		return "", "", uuid.Nil, false
	}
	defer func() { _ = tx.Rollback() }()
	// Approval grants nothing after its signing-in session is revoked, locked or restricted
	c.Request.Header.Set("Authorization", entry.Authorization)
	// The approver authenticates on the TV's request, and its device row must not take the TV's User-Agent
	c.Request.Header.Del("User-Agent")
	if !s.authenticateContext(c) {
		return "", "", uuid.Nil, true
	}
	if requestKidsModeActive(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "kids_mode_active"})
		return "", "", uuid.Nil, true
	}
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return "", "", uuid.Nil, false
	}
	id, token, err = mintDeviceToken(ctx, tx, userID, entry.Identity.Name, c.ClientIP(), entry.DeviceID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create device token"})
		return "", "", uuid.Nil, false
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create device token"})
		return "", "", uuid.Nil, false
	}
	return id, token, userID, true
}
