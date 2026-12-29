// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests refresh token rotation and chain revocation under concurrent requests, replays and storage failures

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var refreshTestIP atomic.Uint32

// Every request needs its own IPv6 network, or the rate limiter answers the later ones
func authTestRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = fmt.Sprintf("[2001:db8:0:%x::1]:1234", refreshTestIP.Add(1))
	return request
}

func refreshRequest(s *Server, token string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = authTestRequest(http.MethodPost, "/api/auth/refresh", fmt.Sprintf(`{"refresh_token":%q}`, token))
	s.refreshSession(c)
	return recorder
}

// The fixture's own sessions hold refresh tokens too, so counts are taken per chain
func refreshChainTokens(t *testing.T, f *authzFixture, chain uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE chain = $1`, chain).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func refreshChain(t *testing.T, f *authzFixture, token string) uuid.UUID {
	t.Helper()
	chain, err := f.server.refreshTokenChain(t.Context(), f.db, token)
	if err != nil || chain == uuid.Nil {
		t.Fatalf("token has no chain: %v", err)
	}
	return chain
}

func newRefreshToken(t *testing.T, f *authzFixture) string {
	t.Helper()
	chain := uuid.New()
	f.exec(`INSERT INTO auth_sessions (id, user_id, device_id, expires_at) VALUES ($1, $2, $3, $4)`, chain, f.viewer, webDevicePrefix+uuid.NewString(), time.Now().Add(refreshTokenLifetime))
	token, _, err := f.server.mintRefreshToken(context.Background(), f.db, f.viewer, chain, "")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Signs out through the router, so the route's own middleware runs
func logoutRequest(s *Server, token, authorization string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := authTestRequest(http.MethodPost, "/api/auth/logout", fmt.Sprintf(`{"refresh_token":%q}`, token))
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	s.router.ServeHTTP(recorder, request)
	return recorder
}

func expiredAccessToken(t *testing.T, f *authzFixture) string {
	t.Helper()
	claims := jwt.MapClaims{
		"user_id":  f.viewer.String(),
		"username": "authz-" + f.viewer.String(),
		"is_admin": false,
		"exp":      time.Now().Add(-time.Hour).Unix(),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(f.server.config.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func rotateRefreshToken(t *testing.T, f *authzFixture, token string) string {
	t.Helper()
	response := refreshRequest(f.server, token)
	if response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	var auth AuthResponse
	if err := json.Unmarshal(response.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	return auth.RefreshToken
}

func TestConcurrentRefreshReturnsOneReplacement(t *testing.T) {
	f := newAuthzFixture(t)
	token := newRefreshToken(t, f)
	chain := refreshChain(t, f, token)
	const clients = 8
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, clients)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			<-start
			responses <- refreshRequest(f.server, token)
		})
	}
	close(start)
	wg.Wait()
	close(responses)
	successes := 0
	var replacement string
	for response := range responses {
		switch response.Code {
		case http.StatusOK:
			successes++
			var auth AuthResponse
			if err := json.Unmarshal(response.Body.Bytes(), &auth); err != nil {
				t.Fatal(err)
			}
			if auth.RefreshToken == "" || auth.RefreshToken == token || auth.User.ID != f.viewer || auth.Token == "" || auth.RefreshExpiresAt == nil {
				t.Error("rotation must return a complete replacement session")
			}
			if replacement != "" && replacement != auth.RefreshToken {
				t.Error("concurrent refresh returned a different replacement")
			}
			replacement = auth.RefreshToken
		default:
			t.Errorf("unexpected refresh status %d", response.Code)
		}
	}
	if successes != clients {
		t.Errorf("%d refreshes succeeded, want %d", successes, clients)
	}
	if remaining := refreshChainTokens(t, f, chain); remaining != 1 {
		t.Errorf("%d refresh tokens remain, want 1", remaining)
	}
}

func TestRefreshStorageFailurePreservesSession(t *testing.T) {
	for _, operation := range []string{"DELETE", "INSERT"} {
		t.Run(operation, func(t *testing.T) {
			f := newAuthzFixture(t)
			token := newRefreshToken(t, f)
			removeFault := dbtest.FailWrites(t, f.db, "refresh_tokens", operation)
			if response := refreshRequest(f.server, token); response.Code != http.StatusServiceUnavailable {
				t.Errorf("storage failure returned %d, want 503", response.Code)
			}
			removeFault()
			if response := refreshRequest(f.server, token); response.Code != http.StatusOK {
				t.Errorf("retry returned %d, want 200", response.Code)
			}
		})
	}
}

func TestRefreshUnavailableDatabaseIsRetryable(t *testing.T) {
	f := newAuthzFixture(t)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if response := refreshRequest(f.server, "mrt_unavailable_database"); response.Code != http.StatusServiceUnavailable {
		t.Errorf("unavailable database returned %d, want 503", response.Code)
	}
}

func TestRefreshRejectsExpiredAndLockedSessions(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprintf("locked_%t", locked), func(t *testing.T) {
			f := newAuthzFixture(t)
			token := newRefreshToken(t, f)
			chain := refreshChain(t, f, token)
			if locked {
				f.exec(`UPDATE users SET locked = TRUE WHERE id = $1`, f.viewer)
			} else {
				f.exec(`UPDATE refresh_tokens SET expires_at = $1 WHERE user_id = $2`, time.Now().Add(-time.Hour), f.viewer)
			}
			if response := refreshRequest(f.server, token); response.Code != http.StatusUnauthorized {
				t.Errorf("invalid session returned %d, want 401", response.Code)
			}
			if refreshChainTokens(t, f, chain) != 0 {
				t.Error("invalid token was not consumed")
			}
		})
	}
}

func TestRefreshGraceCannotExtendOrReviveSession(t *testing.T) {
	for _, invalidation := range []string{"elapsed", "rotated", "revoked", "locked"} {
		t.Run(invalidation, func(t *testing.T) {
			f := newAuthzFixture(t)
			old := newRefreshToken(t, f)
			replacement := rotateRefreshToken(t, f, old)
			var until time.Time
			if err := f.db.QueryRow(`SELECT valid_until FROM refresh_rotations WHERE previous_hash = $1`, sha256Hex(old)).Scan(&until); err != nil {
				t.Fatal(err)
			}
			if response := refreshRequest(f.server, old); response.Code != http.StatusOK {
				t.Fatal(response.Body.String())
			}
			var after time.Time
			if err := f.db.QueryRow(`SELECT valid_until FROM refresh_rotations WHERE previous_hash = $1`, sha256Hex(old)).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if !until.Equal(after) {
				t.Fatal("replay extended grace")
			}
			switch invalidation {
			case "elapsed":
				f.exec(`UPDATE refresh_rotations SET valid_until = $1`, time.Now().Add(-time.Second))
			case "rotated":
				if response := refreshRequest(f.server, replacement); response.Code != http.StatusOK {
					t.Fatal(response.Body.String())
				}
			case "revoked":
				_ = revokeUserSessions(context.Background(), f.db, f.viewer)
			case "locked":
				f.exec(`UPDATE users SET locked = TRUE WHERE id = $1`, f.viewer)
			}
			if response := refreshRequest(f.server, old); response.Code != http.StatusUnauthorized {
				t.Fatalf("invalidated grace = %d", response.Code)
			}
		})
	}
}

// Once the grace has passed thief and owner both hold a token, so a replay must end the chain for both
func TestRefreshReuseAfterGraceRevokesTheFamily(t *testing.T) {
	f := newAuthzFixture(t)
	old := newRefreshToken(t, f)
	chain := refreshChain(t, f, old)
	replacement := rotateRefreshToken(t, f, old)
	f.exec(`UPDATE refresh_rotations SET valid_until = $1`, time.Now().Add(-time.Second))

	if response := refreshRequest(f.server, old); response.Code != http.StatusUnauthorized {
		t.Fatalf("replayed predecessor = %d, want 401", response.Code)
	}
	if remaining := refreshChainTokens(t, f, chain); remaining != 0 {
		t.Errorf("%d refresh tokens survived the replay, want 0", remaining)
	}
	if response := refreshRequest(f.server, replacement); response.Code != http.StatusUnauthorized {
		t.Errorf("the successor still refreshes after a replay: %d", response.Code)
	}
}

// Stolen tokens are replayed long after the thief rotated on, so any ancestor must end the chain
func TestReplayOfAnOlderAncestorEndsTheFamily(t *testing.T) {
	f := newAuthzFixture(t)
	first := newRefreshToken(t, f)
	live := rotateRefreshToken(t, f, rotateRefreshToken(t, f, first))

	if response := refreshRequest(f.server, first); response.Code != http.StatusUnauthorized {
		t.Fatalf("replayed ancestor = %d, want 401", response.Code)
	}
	if response := refreshRequest(f.server, live); response.Code != http.StatusUnauthorized {
		t.Errorf("the live token of the replayed chain still refreshes: %d", response.Code)
	}
}

// Signing in twice gives two chains, and a theft on one may not sign the other device out
func TestReplayEndsOnlyTheSessionItBelongsTo(t *testing.T) {
	f := newAuthzFixture(t)
	stolen := newRefreshToken(t, f)
	other := newRefreshToken(t, f)
	live := rotateRefreshToken(t, f, stolen)
	f.exec(`UPDATE refresh_rotations SET valid_until = $1`, time.Now().Add(-time.Second))

	if response := refreshRequest(f.server, stolen); response.Code != http.StatusUnauthorized {
		t.Fatalf("replayed predecessor = %d, want 401", response.Code)
	}
	if response := refreshRequest(f.server, live); response.Code != http.StatusUnauthorized {
		t.Errorf("the stolen chain survived its own replay: %d", response.Code)
	}
	if response := refreshRequest(f.server, other); response.Code != http.StatusOK {
		t.Errorf("the second sign-in was revoked by a replay against the first: %d", response.Code)
	}
}

// Clients whose answer was lost repeat the request and get the same successor rather than a revocation
func TestRefreshWithinGraceReturnsTheSameSuccessor(t *testing.T) {
	f := newAuthzFixture(t)
	old := newRefreshToken(t, f)
	replacement := rotateRefreshToken(t, f, old)
	if again := rotateRefreshToken(t, f, old); again != replacement {
		t.Error("the grace answered with a different successor")
	}
	if response := refreshRequest(f.server, replacement); response.Code != http.StatusOK {
		t.Errorf("the successor stopped working after a replay within the grace: %d", response.Code)
	}
}

// An expired or mistyped token is the everyday case and must cost the account nothing
func TestRefreshWithAnUnknownTokenKeepsTheSession(t *testing.T) {
	f := newAuthzFixture(t)
	live := newRefreshToken(t, f)
	chain := refreshChain(t, f, live)
	for _, token := range []string{refreshTokenPrefix + "unknown-token", f.server.refreshReplacement(refreshTokenPrefix + "never-minted")} {
		if response := refreshRequest(f.server, token); response.Code != http.StatusUnauthorized {
			t.Fatalf("unknown token = %d, want 401", response.Code)
		}
	}
	if remaining := refreshChainTokens(t, f, chain); remaining != 1 {
		t.Errorf("%d refresh tokens remain, want the live one untouched", remaining)
	}
	if response := refreshRequest(f.server, live); response.Code != http.StatusOK {
		t.Errorf("the live session was revoked by an unknown token: %d", response.Code)
	}
}

func TestRefreshReceiptFailureRollsBackRotation(t *testing.T) {
	f := newAuthzFixture(t)
	old := newRefreshToken(t, f)
	remove := dbtest.FailWrites(t, f.db, "refresh_rotations", "INSERT")
	if response := refreshRequest(f.server, old); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("receipt failure = %d", response.Code)
	}
	remove()
	if response := refreshRequest(f.server, old); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
}

func TestLogoutDuringRefreshGraceRevokesReplacement(t *testing.T) {
	f := newAuthzFixture(t)
	old := newRefreshToken(t, f)
	replacement := rotateRefreshToken(t, f, old)
	if response := logoutRequest(f.server, old, ""); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	for _, token := range []string{old, replacement} {
		if response := refreshRequest(f.server, token); response.Code != http.StatusUnauthorized {
			t.Fatalf("logout left a usable token: %d", response.Code)
		}
	}
}

// The access token lives 24 hours and the refresh token 30 days, so sign-out must work without the shorter one
func TestLogoutWithoutALiveAccessTokenEndsTheSession(t *testing.T) {
	for _, header := range []string{"none", "expired", "malformed"} {
		t.Run(header, func(t *testing.T) {
			f := newAuthzFixture(t)
			token := newRefreshToken(t, f)
			authorization := map[string]string{
				"none":      "",
				"expired":   "Bearer " + expiredAccessToken(t, f),
				"malformed": "Bearer not-a-token",
			}[header]
			if response := logoutRequest(f.server, token, authorization); response.Code != http.StatusOK {
				t.Fatalf("logout = %d, want 200", response.Code)
			}
			if response := refreshRequest(f.server, token); response.Code != http.StatusUnauthorized {
				t.Errorf("the refresh token survived sign-out: %d", response.Code)
			}
		})
	}
}

// Takes the token instead of a session, so it may not become an oracle for which tokens exist
func TestLogoutWithAnUnusableTokenAnswersTheSame(t *testing.T) {
	f := newAuthzFixture(t)
	live := newRefreshToken(t, f)
	for _, token := range []string{"", "not-a-refresh-token", refreshTokenPrefix + "never-minted"} {
		if response := logoutRequest(f.server, token, ""); response.Code != http.StatusOK {
			t.Fatalf("logout with %q = %d, want 200", token, response.Code)
		}
	}
	if response := refreshRequest(f.server, live); response.Code != http.StatusOK {
		t.Errorf("an unknown token ended the live session: %d", response.Code)
	}
}

func TestLogoutRevokesOnlyThePresentedDeviceToken(t *testing.T) {
	f := newAuthzFixture(t)
	for _, token := range []string{"mtk_presented", "mtk_other"} {
		if _, err := f.db.Exec(`INSERT INTO device_tokens (user_id, name, token_hash) VALUES ($1, $2, $3)`,
			f.viewer, token, sha256Hex(token)); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"mtk_presented", "mtk_presented", "mtk_unknown"} {
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, authTestRequest(http.MethodPost, "/api/auth/logout",
			fmt.Sprintf(`{"device_token":%q}`, token)))
		if recorder.Code != http.StatusOK {
			t.Fatalf("logout = %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	var hash string
	if err := f.db.QueryRow(`SELECT token_hash FROM device_tokens WHERE user_id = $1`, f.viewer).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash != sha256Hex("mtk_other") {
		t.Fatal("logout revoked another device or left the presented token usable")
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM device_tokens WHERE user_id = $1`, f.viewer).Scan(&count); err != nil || count != 1 {
		t.Fatalf("remaining devices = %d, error = %v", count, err)
	}
}
