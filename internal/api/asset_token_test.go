// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the token purposes. An asset or stream token must never open the API

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func TestScopedTokensCannotOpenTheAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{config: &config.Config{JWTSecret: "purpose-test"}}
	userID := uuid.New().String()
	asset, err := jwt.NewWithClaims(jwt.SigningMethodHS256, assetTokenClaims{
		UserID: userID, Purpose: tokenPurposeAsset,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString([]byte(server.config.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := server.signStreamToken(streamTokenClaims{FileID: uuid.New().String(), UserID: userID}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	legacyStream, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id": userID, "file_id": uuid.New().String(), "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(server.config.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/api/me", server.requireAuth, func(c *gin.Context) { c.Status(http.StatusOK) })
	for name, token := range map[string]string{"asset": asset, "stream": stream, "stream without purpose": legacyStream} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s token opened the API with status %d", name, rec.Code)
		}
	}
}

func (f *authzFixture) assetToken(t *testing.T, session string) string {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/me/asset-token", "", session, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("asset token answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Token == "" {
		t.Fatalf("asset token body %s: %v", recorder.Body.String(), err)
	}
	return body.Token
}

func TestAssetEndpointsAcceptOnlyAssetTokens(t *testing.T) {
	f := newAuthzFixture(t)
	server := f.server
	userID := f.viewer.String()
	live := liveAuthSession(t, f.db, f.viewer)
	stream, _ := server.signStreamToken(streamTokenClaims{FileID: uuid.New().String(), UserID: userID}, time.Now())
	hour := jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	cases := map[string]struct {
		token string
		ok    bool
	}{
		"asset token opens artwork":                     {f.assetToken(t, f.viewerToken), true},
		"session token cannot open artwork":             {f.viewerToken, false},
		"stream token cannot open artwork":              {stream, false},
		"asset token naming no credential is refused":   {mustSign(t, server.config.JWTSecret, assetTokenClaims{UserID: userID, Purpose: tokenPurposeAsset, RegisteredClaims: hour}), false},
		"asset token of an ended session is refused":    {mustSign(t, server.config.JWTSecret, assetTokenClaims{UserID: userID, Purpose: tokenPurposeAsset, AuthSessionID: uuid.NewString(), RegisteredClaims: hour}), false},
		"asset token of another user's session refused": {mustSign(t, server.config.JWTSecret, assetTokenClaims{UserID: f.admin.String(), Purpose: tokenPurposeAsset, AuthSessionID: live, RegisteredClaims: hour}), false},
		"expired asset token is refused":                {mustSign(t, server.config.JWTSecret, assetTokenClaims{UserID: userID, Purpose: tokenPurposeAsset, AuthSessionID: live, ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))}), false},
		"asset token without an expiry is refused":      {mustSign(t, server.config.JWTSecret, assetTokenClaims{UserID: userID, Purpose: tokenPurposeAsset, AuthSessionID: live}), false},
		"garbage is refused":                            {"nope", false},
		"asset token of another secret is refused":      {mustSign(t, "other", assetTokenClaims{UserID: userID, Purpose: tokenPurposeAsset, AuthSessionID: live, RegisteredClaims: hour}), false},
	}
	for name, tc := range cases {
		if _, got := server.assetTokenViewer(tc.token); got != tc.ok {
			t.Errorf("%s: accepted = %v", name, got)
		}
	}
}

func mustSign(t *testing.T, secret string, claims jwt.Claims) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestAdminSocketsTakeOnlyAnUnlockedAdminSession(t *testing.T) {
	f := newAuthzFixture(t)
	s := f.server
	asset, err := jwt.NewWithClaims(jwt.SigningMethodHS256, assetTokenClaims{
		UserID: f.admin.String(), Purpose: tokenPurposeAsset,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString([]byte(s.config.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := s.signStreamToken(streamTokenClaims{FileID: uuid.New().String(), UserID: f.admin.String()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	device := deviceTokenPrefix + uuid.NewString()
	f.exec(`INSERT INTO device_tokens (user_id, name, token_hash) VALUES ($1, 'Phone', $2)`, f.admin, sha256Hex(device))

	srv := httptest.NewServer(s.router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws/alerts"
	dial := func(t *testing.T, token string) (int, []byte) {
		t.Helper()
		dialer := websocket.Dialer{Subprotocols: []string{wsTokenSubprotocol, wsTokenProtocolPrefix + token}}
		conn, resp, err := dialer.Dial(wsURL, nil)
		if resp == nil {
			t.Fatalf("dial: %v", err)
		}
		if conn != nil {
			conn.Close()
		}
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}

	cases := []struct {
		name  string
		token string
		want  int
	}{
		{"admin session opens", f.adminToken, http.StatusSwitchingProtocols},
		{"admin device token opens", device, http.StatusSwitchingProtocols},
		{"viewer session stays out", f.viewerToken, http.StatusUnauthorized},
		{"admin asset token stays out", asset, http.StatusUnauthorized},
		{"admin stream token stays out", stream, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		if code, _ := dial(t, tc.token); code != tc.want {
			t.Errorf("%s: answered %d, want %d", tc.name, code, tc.want)
		}
	}

	f.exec(`UPDATE users SET locked = TRUE WHERE id = $1`, f.admin)
	code, body := dial(t, f.adminToken)
	if code != http.StatusForbidden {
		t.Errorf("a locked admin's session answered %d, want 403", code)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var refusal map[string]any
	if err := decoder.Decode(&refusal); err != nil {
		t.Fatalf("refusal body %q: %v", body, err)
	}
	if err := decoder.Decode(&refusal); err != io.EOF {
		t.Errorf("refusal body %q carries more than one answer", body)
	}

	f.exec(`UPDATE users SET locked = FALSE WHERE id = $1`, f.admin)
	f.exec(`DELETE FROM auth_sessions WHERE user_id = $1`, f.admin)
	if code, _ := dial(t, f.adminToken); code != http.StatusUnauthorized {
		t.Errorf("a revoked admin session answered %d, want 401", code)
	}
}

func TestRefusedAssetTokensStayOutOfTheCache(t *testing.T) {
	f := newAuthzFixture(t)
	for i := range 50 {
		if _, ok := f.server.assetBearerViewer("made-up-" + strings.Repeat("x", i)); ok {
			t.Fatal("a made-up token was accepted")
		}
	}
	if _, ok := f.server.assetBearerViewer(f.assetToken(t, f.viewerToken)); !ok {
		t.Fatal("a live asset token was refused")
	}
	f.server.assetViewersMu.Lock()
	cached := len(f.server.assetViewers)
	f.server.assetViewersMu.Unlock()
	if cached != 1 {
		t.Errorf("cache holds %d entries, want only the accepted token", cached)
	}
}
