// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for how plugin hook answers reach the browser

package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/gin-gonic/gin"
)

// The public callback page lives in the Matinee origin next to the stored session, so plugin markup may not run scripts
func TestPluginHookMarkupIsSandboxed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	writeHookBody(c, plugins.HookResponse{Body: "<script>steal()</script>"}, "text/html; charset=utf-8")
	if got := recorder.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandbox", got)
	}
	if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
}

// Plugins read and set only cookies under their own prefix, and page scripts cannot reach them
func TestPluginCallbackCookiesStayWithThePlugin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/api/plugins/oidc-sso/callback?code=1", nil)
	c.Params = gin.Params{{Key: "pluginId", Value: "oidc-sso"}}
	c.Request.AddCookie(&http.Cookie{Name: "mtp_oidc-sso_state", Value: "own"})
	c.Request.AddCookie(&http.Cookie{Name: "mtp_other_state", Value: "foreign"})
	c.Request.AddCookie(&http.Cookie{Name: "session", Value: "secret"})
	f := newAuthzFixture(t)
	req := f.server.buildHookRequest(c)
	if len(req.Cookies) != 1 || req.Cookies["state"] != "own" {
		t.Errorf("cookies handed over = %v, want only the plugin's own state", req.Cookies)
	}
	if _, leaked := req.Headers["cookie"]; leaked {
		t.Error("the raw cookie header reached the plugin")
	}

	req.BaseURL = "https://watch.example.test/api"
	setHookCookies(c, "oidc-sso", req, []plugins.HookCookie{{Name: "state", Value: "next", MaxAge: 600}})
	set := recorder.Result().Cookies()
	if len(set) != 1 || set[0].Name != "mtp_oidc-sso_state" || !set[0].HttpOnly || !set[0].Secure ||
		set[0].SameSite != http.SameSiteLaxMode || set[0].Path != "" {
		t.Errorf("set cookies = %+v, want one prefixed, HttpOnly, Secure, Lax cookie without a path", set)
	}
}

// The callback needs no session, so whatever a caller puts into the address may not buy it more tries
func TestPluginCallbacksShareOneBudgetPerClient(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.plugins = plugins.NewManager(plugins.Deps{DB: f.db, Dir: t.TempDir(), Secret: f.server.config.JWTSecret})
	t.Cleanup(func() { _ = f.server.plugins.Shutdown(context.Background()) })
	saved := pluginCallbackLimiter
	pluginCallbackLimiter = newRateLimiter(3, time.Minute)
	t.Cleanup(func() { pluginCallbackLimiter = saved })
	visit := func(client, pluginID string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/plugins/"+pluginID+"/callback", nil)
		req.RemoteAddr = client + ":4000"
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		return recorder.Code
	}
	for n := range 3 {
		if code := visit("198.51.100.7", fmt.Sprintf("made-up-%d", n)); code != http.StatusNotFound {
			t.Fatalf("call %d answered %d, want 404 for an unknown plugin", n+1, code)
		}
	}
	if code := visit("198.51.100.7", "made-up-4"); code != http.StatusTooManyRequests {
		t.Errorf("a new plugin id answered %d after the budget was spent, want 429", code)
	}
	if code := visit("198.51.100.8", "made-up-1"); code != http.StatusNotFound {
		t.Errorf("another client answered %d, want its own budget", code)
	}
	if kept := len(pluginCallbackLimiter.buckets); kept != 2 {
		t.Errorf("%d keys are kept for two clients", kept)
	}
}

func TestAppSignInReturnsToTheAppWithABoundTicket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const verifier = "an-app-secret-of-at-least-forty-three-characters"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	visit := func(target string, cookie string) (string, []*http.Cookie) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest("GET", target, nil)
		if cookie != "" {
			c.Request.AddCookie(&http.Cookie{Name: appSignInCookie, Value: cookie})
		}
		return appSignInChallenge(c, true), recorder.Result().Cookies()
	}

	got, set := visit("/api/plugins/oidc-sso/callback?start=1&app_challenge="+challenge, "")
	if got != challenge || len(set) != 1 || set[0].Value != challenge || !set[0].HttpOnly || !set[0].Secure || set[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("app start gave %q and cookies %+v", got, set)
	}
	if got, _ := visit("/api/plugins/oidc-sso/callback?code=1", challenge); got != challenge {
		t.Errorf("the provider's return read challenge %q", got)
	}
	if got, set := visit("/api/plugins/oidc-sso/callback?start=1", challenge); got != "" || len(set) != 1 || set[0].MaxAge >= 0 {
		t.Errorf("a browser start kept the app challenge: %q %+v", got, set)
	}
	if got, _ := visit("/api/plugins/oidc-sso/callback?start=1&app_challenge=short", ""); got != "" {
		t.Errorf("a malformed challenge was accepted: %q", got)
	}

	ticket := plugins.IssueAuthTicket("oidc-sso", plugins.Identity{ID: "sub-1", Username: "anna"})
	web := "https://watch.example.test/login?sso_ticket=" + ticket
	if got := appSignInRedirect(web, ""); got != web {
		t.Errorf("a browser sign-in was redirected to %q", got)
	}
	if got := appSignInRedirect("https://idp.example.test/authorize?state=1", challenge); !strings.HasPrefix(got, "https://idp.example.test/") {
		t.Errorf("the redirect to the provider became %q", got)
	}
	if got := appSignInRedirect(web, challenge); got != appSignInReturn+ticket {
		t.Fatalf("app sign-in redirected to %q", got)
	}
	if _, _, ok := plugins.ClaimAuthTicket(ticket, ""); ok {
		t.Error("the ticket of an app sign-in was redeemed without the verifier")
	}
	if _, _, ok := plugins.ClaimAuthTicket(ticket, verifier); !ok {
		t.Error("the ticket of an app sign-in refused the app's verifier")
	}
	plugins.ReleaseAuthTicket(ticket, true)
}
