// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the stream token access re-check

package api

import (
	"database/sql"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Every minted stream token names the session or device token it came from, so test tokens need a live one too
func liveAuthSession(t *testing.T, db *sql.DB, userID uuid.UUID) string {
	t.Helper()
	sessionID := uuid.New()
	if _, err := db.Exec(`INSERT INTO auth_sessions (id, user_id, device_id, expires_at) VALUES ($1, $2, $3, $4)`,
		sessionID, userID, webDevicePrefix+uuid.NewString(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	return sessionID.String()
}

func TestCheckStreamAccessFailsClosedOnMalformedClaims(t *testing.T) {
	server := &Server{}
	cases := map[string]streamTokenClaims{
		"user id":  {UserID: "not-a-uuid", FileID: "2b0e2c0e-6d3a-4a8f-9c4a-6b5a1f0e0d11"},
		"file id":  {UserID: "2b0e2c0e-6d3a-4a8f-9c4a-6b5a1f0e0d11", FileID: "nope"},
		"both ids": {},
	}
	for name, claims := range cases {
		if server.checkStreamAccess(&claims) {
			t.Errorf("%s: malformed claims were granted access", name)
		}
	}
}

func TestStreamAccessNeedsTheCredentialThatMintedIt(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	f.server.streamAuth = map[string]streamAuthEntry{}
	session := liveAuthSession(t, f.db, f.userID)
	cases := []struct {
		name   string
		claims streamTokenClaims
		want   bool
	}{
		{"live session streams", streamTokenClaims{UserID: f.userID.String(), FileID: f.fileID.String(), AuthSessionID: session}, true},
		{"token naming no credential is refused", streamTokenClaims{UserID: f.userID.String(), FileID: f.fileID.String()}, false},
		{"token without a user is refused", streamTokenClaims{FileID: f.fileID.String()}, false},
		{"session of another user is refused", streamTokenClaims{UserID: uuid.NewString(), FileID: f.fileID.String(), AuthSessionID: session}, false},
	}
	for _, tc := range cases {
		if got := f.server.streamAccessStillValid(&tc.claims); got != tc.want {
			t.Errorf("%s: access = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRevokingADeviceEndsItsRunningStreams(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	f.server.streamAuth = map[string]streamAuthEntry{}
	tokenID := uuid.New()
	f.exec(`INSERT INTO device_tokens (id, user_id, name, token_hash) VALUES ($1, $2, 'Phone', 'hash-revoke-test')`, tokenID, f.userID)
	claims := streamTokenClaims{UserID: f.userID.String(), FileID: f.fileID.String(), DeviceTokenID: tokenID.String(), DeviceID: tokenDevicePrefix + tokenID.String()}
	if !f.server.streamAccessStillValid(&claims) {
		t.Fatal("a live device token was refused its own stream")
	}
	f.exec(`DELETE FROM device_tokens WHERE id = $1`, tokenID)
	if f.server.streamAccessStillValid(&claims) {
		t.Error("a revoked device token kept its running stream")
	}
}

func TestOnlyAnHS256StreamTokenOpensAStream(t *testing.T) {
	server := &Server{config: &config.Config{JWTSecret: "stream-parse-test"}}
	claims := streamTokenClaims{UserID: uuid.NewString(), FileID: uuid.NewString(), AuthSessionID: uuid.NewString()}
	expires := jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	sign := func(method jwt.SigningMethod, purpose string, registered jwt.RegisteredClaims) string {
		c := claims
		c.Purpose = purpose
		c.RegisteredClaims = registered
		token, err := jwt.NewWithClaims(method, c).SignedString([]byte(server.config.JWTSecret))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	minted, err := server.signStreamToken(claims, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		token string
		ok    bool
	}{
		{"minted stream token opens", minted, true},
		{"token without a purpose is refused", sign(jwt.SigningMethodHS256, "", expires), false},
		{"asset token is refused", sign(jwt.SigningMethodHS256, tokenPurposeAsset, expires), false},
		{"HS512 token is refused", sign(jwt.SigningMethodHS512, tokenPurposeStream, expires), false},
		{"token without an expiry is refused", sign(jwt.SigningMethodHS256, tokenPurposeStream, jwt.RegisteredClaims{}), false},
	}
	for _, tc := range cases {
		if _, err := server.parseStreamToken(tc.token); (err == nil) != tc.ok {
			t.Errorf("%s: accepted = %v", tc.name, err == nil)
		}
	}
}
