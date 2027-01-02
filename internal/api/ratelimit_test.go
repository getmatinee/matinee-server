// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the credential limiters key on the socket address unless a configured proxy forwarded it, and that wrong passwords also count per account

package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// Builds a server from the shipped defaults, and an empty trustedProxies trusts loopback alone
func newConfigServer(t *testing.T, trustedProxies string) *Server {
	t.Helper()
	root := t.TempDir()
	t.Setenv("PATH", root)
	t.Setenv("TRUSTED_PROXIES", trustedProxies)
	t.Setenv("JWT_SECRET", "rate-limit-test-secret-with-at-least-32-bytes")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.MediaPath = root
	cfg.MetadataCachePath = filepath.Join(root, "metadata")
	cfg.HLSCachePath = filepath.Join(root, "hls")
	cfg.BrandingPath = filepath.Join(root, "branding")
	cfg.PluginsPath = filepath.Join(root, "plugins")
	server := NewServer(cfg, dbtest.Open(t))
	t.Cleanup(server.backgroundCancel)
	return server
}

// Rotating X-Forwarded-For is free, so a client picking its own limiter key would have no sign-in limit at all
func TestForwardedHeaderCannotSplitTheLimiterKey(t *testing.T) {
	server := newConfigServer(t, "")
	limited := 0
	for attempt := range 14 {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
			strings.NewReader(fmt.Sprintf(`{"username":"nobody%d","password":"wrong-password"}`, attempt)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", attempt+1))
		req.RemoteAddr = "198.18.7.7:41000"
		recorder := httptest.NewRecorder()
		server.router.ServeHTTP(recorder, req)
		if recorder.Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Error("a spoofed forwarded address bought a fresh login budget for every attempt")
	}
}

func TestClientAddressComesFromTheSocketUnlessAProxyIsTrusted(t *testing.T) {
	server := newConfigServer(t, "")
	server.router.GET("/test/client-ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })

	cases := []struct {
		name      string
		remote    string
		forwarded string
		want      string
	}{
		{"a public peer keeps its socket address", "198.18.7.9:41000", "203.0.113.5", "198.18.7.9"},
		{"a chain of hops is ignored as well", "198.18.7.9:41000", "203.0.113.5, 203.0.113.6", "198.18.7.9"},
		{"an unset header changes nothing", "198.18.7.9:41000", "", "198.18.7.9"},
		{"loopback is trusted, since a proxy on the host is the default", "127.0.0.1:41000", "203.0.113.5", "203.0.113.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test/client-ip", nil)
			req.RemoteAddr = tc.remote
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			recorder := httptest.NewRecorder()
			server.router.ServeHTTP(recorder, req)
			if got := recorder.Body.String(); got != tc.want {
				t.Errorf("client address = %q, want %q", got, tc.want)
			}
		})
	}
}

// Proxies append the address they saw, so the last entry is theirs and anything the client put in front is ignored
func TestATrustedProxyNamesTheClientAndCannotBeTalkedPast(t *testing.T) {
	server := newConfigServer(t, "10.89.0.0/24")
	server.router.GET("/test/client-ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })

	cases := []struct {
		name      string
		remote    string
		forwarded string
		want      string
	}{
		{"a trusted peer hands over the address it forwarded", "10.89.0.2:41000", "203.0.113.5", "203.0.113.5"},
		{"an address the client put in front of it is ignored", "10.89.0.2:41000", "198.51.100.9, 203.0.113.5", "203.0.113.5"},
		{"so is one that names the proxy network itself", "10.89.0.2:41000", "10.89.0.7, 203.0.113.5", "203.0.113.5"},
		{"without a header the trusted peer is the client", "10.89.0.2:41000", "", "10.89.0.2"},
		{"a peer outside the block keeps its socket address", "198.18.7.9:41000", "203.0.113.5", "198.18.7.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/test/client-ip", nil)
			req.RemoteAddr = tc.remote
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			recorder := httptest.NewRecorder()
			server.router.ServeHTTP(recorder, req)
			if got := recorder.Body.String(); got != tc.want {
				t.Errorf("client address = %q, want %q", got, tc.want)
			}
		})
	}
}

// Without the proxy in the list every client shares one budget, so one account's failed sign-ins lock out everybody
func TestATrustedProxyGivesEachClientItsOwnLimiterBudget(t *testing.T) {
	server := newConfigServer(t, "10.89.0.0/24")
	resetLoginLimiter()
	limited := 0
	for attempt := range 14 {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
			strings.NewReader(fmt.Sprintf(`{"username":"nobody%d","password":"wrong-password"}`, attempt)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", attempt+1))
		req.RemoteAddr = "10.89.0.2:41000"
		recorder := httptest.NewRecorder()
		server.router.ServeHTTP(recorder, req)
		if recorder.Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 0 {
		t.Errorf("%d of 14 distinct clients behind the proxy were refused, so they share one budget", limited)
	}
}

// Spreading guesses over many addresses must not reset the account's budget, and the right password waits the window out too
func TestWrongPasswordsAreCountedPerAccountAcrossAddresses(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	hash, err := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	username := "authz-" + f.viewer.String()
	login := func(attempt int, password string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4000", attempt+1)
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		return recorder.Code
	}
	for attempt := range passwordFailures.max {
		if code := login(attempt, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d answered %d", attempt+1, code)
		}
	}
	if code := login(100, "right-password"); code != http.StatusTooManyRequests {
		t.Errorf("the account accepted a sign-in after %d wrong passwords, answered %d", passwordFailures.max, code)
	}
	if code := f.do(t, http.MethodPost, "/api/me/totp/disable", `{"password":"right-password"}`, f.viewerToken, false).Code; code != http.StatusTooManyRequests {
		t.Errorf("the password re-check ignored the exhausted budget, answered %d", code)
	}
	if code := f.do(t, http.MethodPost, "/api/auth/login", fmt.Sprintf(`{"username":"authz-%s","password":"wrong"}`, f.admin), "", false).Code; code != http.StatusUnauthorized {
		t.Errorf("another account was throttled too, answered %d", code)
	}
}

// Every IPv6 client picks from a whole /64, so counting single addresses would hand it a fresh budget per attempt
func TestTheLimiterCountsAnIPv6NetworkAsOneClient(t *testing.T) {
	server := newConfigServer(t, "10.89.0.0/24")
	server.router.GET("/test/client-key", func(c *gin.Context) { c.String(http.StatusOK, clientKey(c)) })
	for _, tc := range []struct {
		name      string
		remote    string
		forwarded string
		want      string
	}{
		{"an IPv4 peer", "198.18.7.9:41000", "", "198.18.7.9"},
		{"an IPv4 peer on a dual stack socket", "[::ffff:198.18.7.9]:41000", "", "198.18.7.9"},
		{"an IPv6 peer", "[2001:db8:1:2:3:4:5:6]:41000", "", "2001:db8:1:2::"},
		{"a peer in the next network", "[2001:db8:1:3:3:4:5:6]:41000", "", "2001:db8:1:3::"},
		{"a client behind the trusted proxy", "10.89.0.2:41000", "2001:db8:1:2:9::1", "2001:db8:1:2::"},
		{"a header from an untrusted peer", "198.18.7.9:41000", "2001:db8:1:2:9::1", "198.18.7.9"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/test/client-key", nil)
		req.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			req.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		recorder := httptest.NewRecorder()
		server.router.ServeHTTP(recorder, req)
		if got := recorder.Body.String(); got != tc.want {
			t.Errorf("%s counts as %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestEveryAddressLimiterKeysOnTheNetwork(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(resetLoginLimiter)
	for _, tc := range []struct{ method, path, token string }{
		{http.MethodPost, "/api/auth/login", ""},
		{http.MethodPost, "/api/auth/register", ""},
		{http.MethodPost, "/api/auth/refresh", ""},
		{http.MethodPost, "/api/auth/logout", ""},
		{http.MethodPost, "/api/auth/password-reset", ""},
		{http.MethodPost, "/api/auth/password-reset/complete", ""},
		{http.MethodPost, "/api/auth/sso/exchange", ""},
		{http.MethodPost, "/api/auth/registration/start", ""},
		{http.MethodPost, "/api/auth/device/start", ""},
		{http.MethodPost, "/api/me/device-pairing/AAAA-AAAA", f.viewerToken},
	} {
		resetLoginLimiter()
		network := uuid.NewString()
		last := 0
		for host := range 11 {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			req.RemoteAddr = fmt.Sprintf("[2001:db8:%s:%s::%x]:4000", network[:4], network[4:8], host+1)
			recorder := httptest.NewRecorder()
			f.server.router.ServeHTTP(recorder, req)
			last = recorder.Code
		}
		if last != http.StatusTooManyRequests {
			t.Errorf("%s answered %d to the eleventh address of one network, want 429", tc.path, last)
		}
	}

	network := uuid.NewString()
	from := func(host int) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Request.RemoteAddr = fmt.Sprintf("[2001:db8:%s:%s::%x]:4000", network[:4], network[4:8], host)
		return c
	}
	for host := range pinAddressFailures.max {
		countPINAddressFailure(from(host + 1))
	}
	if !pinAddressLocked(from(0xffff)) {
		t.Error("another address of the network got fresh PIN guesses")
	}
}

func TestTheLimiterForgetsLapsedKeysByTime(t *testing.T) {
	limiter := newRateLimiter(3, 20*time.Millisecond)
	for n := range 50 {
		limiter.allow(fmt.Sprint(n))
	}
	time.Sleep(30 * time.Millisecond)
	limiter.allow("next")
	if len(limiter.buckets) != 1 {
		t.Errorf("%d keys are kept after their window, want the live one", len(limiter.buckets))
	}
}

func TestAnOversizedLoginNameIsRefusedBeforeItIsStored(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	for length, want := range map[int]int{255: http.StatusUnauthorized, 256: http.StatusBadRequest} {
		name := strings.Repeat("x", length)
		if code := f.anon(t, http.MethodPost, "/api/auth/login", fmt.Sprintf(`{"username":%q,"password":"wrong"}`, name)); code != want {
			t.Errorf("a name of %d bytes answered %d, want %d", length, code, want)
		}
		if _, stored := passwordFailures.buckets["account:"+name]; stored != (length == 255) {
			t.Errorf("a name of %d bytes is stored = %v", length, stored)
		}
	}
}

// Skipping the comparison for an unknown name would answer it faster, which tells a stranger the accounts apart
func TestAnUnknownLoginNameTakesAsLongAsAWrongPassword(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(resetLoginLimiter)
	hash, err := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	fastest := func(name string) time.Duration {
		best := time.Hour
		for range 4 {
			resetLoginLimiter()
			started := time.Now()
			if code := f.anon(t, http.MethodPost, "/api/auth/login", fmt.Sprintf(`{"username":%q,"password":"wrong"}`, name)); code != http.StatusUnauthorized {
				t.Fatalf("%s answered %d", name, code)
			}
			best = min(best, time.Since(started))
		}
		return best
	}
	known, unknown := fastest("authz-"+f.viewer.String()), fastest("nobody")
	if unknown < known/2 {
		t.Errorf("an unknown name answers after %v and a known one after %v", unknown, known)
	}
}

func TestTheRightPasswordEndsTheCountOfWrongOnes(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	hash, err := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	attempts := 0
	login := func(password string) int {
		attempts++
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, "authz-"+f.viewer.String(), password)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4000", attempts)
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		return recorder.Code
	}
	for round := range 3 {
		for range passwordFailures.max - 1 {
			if code := login("wrong"); code != http.StatusUnauthorized {
				t.Fatalf("round %d: a wrong password answered %d", round+1, code)
			}
		}
		if code := login("right-password"); code != http.StatusOK {
			t.Fatalf("round %d: the right password answered %d", round+1, code)
		}
	}
	for range passwordFailures.max - 1 {
		_ = f.server.verifyAccountPassword(f.viewer, "wrong")
	}
	if err := f.server.verifyAccountPassword(f.viewer, "right-password"); err != nil {
		t.Fatalf("confirming with the right password = %v", err)
	}
	for range passwordFailures.max {
		if err := f.server.verifyAccountPassword(f.viewer, "wrong"); !errors.Is(err, errWrongPassword) {
			t.Fatalf("a wrong password afterwards = %v, want a fresh count", err)
		}
	}
}

// One household behind one address renews many sessions in the same minute
func TestOnlyRefusedRefreshesCountAsAttempts(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	refresh := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", strings.NewReader(fmt.Sprintf(`{"refresh_token":%q}`, token)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.200:4000"
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		return recorder
	}
	for n := range 2 * loginLimiter.max {
		if got := refresh(newRefreshToken(t, f)); got.Code != http.StatusOK {
			t.Fatalf("valid refresh %d answered %d: %s", n+1, got.Code, got.Body)
		}
	}
	for n := range loginLimiter.max {
		if got := refresh(fmt.Sprintf("%sguess-%d", refreshTokenPrefix, n)); got.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d answered %d", n+1, got.Code)
		}
	}
	if got := refresh(refreshTokenPrefix + "one-more"); got.Code != http.StatusTooManyRequests {
		t.Errorf("a guess past the limit answered %d", got.Code)
	}
}
