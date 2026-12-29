// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Public API URL derivation, and which peers may set the forwarded host and scheme

package api

import (
	"net/http/httptest"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
)

func requestFrom(remote string, headers map[string]string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "http://backend:8080/api/auth/register", nil)
	c.Request.RemoteAddr = remote
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	return c
}

// Registration links, the SSO start URL and plugin hooks all append API paths to this value
func TestPublicAPIURLEndsInAPIExactlyOnce(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"a bare site address gains the API path", "https://watch.example.test", "https://watch.example.test/api"},
		{"a trailing slash is not doubled", "https://watch.example.test/", "https://watch.example.test/api"},
		{"an address that already ends in /api is kept", "https://watch.example.test/api/", "https://watch.example.test/api"},
		{"a sub-path deployment keeps its prefix", "https://example.test/matinee", "https://example.test/matinee/api"},
		{"empty stays empty so the request host is used", "", ""},
		{"an address without a scheme is rejected", "watch.example.test", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicAPIURL(tc.in); got != tc.want {
				t.Errorf("normalizePublicAPIURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	f := newAuthzFixture(t)
	if err := f.server.persistServerSettings(models.ServerSettings{PublicAPIURL: "https://watch.example.test"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'server'`)
		f.server.serverSettings = settingCache[models.ServerSettings]{}
	})
	if got := f.server.configuredPublicAPIURL(requestFrom("203.0.113.9:4000", nil)); got != "https://watch.example.test/api" {
		t.Errorf("a stored bare site address resolves to %q", got)
	}
}

// The derived address ends up in verification mails, so a client that is no listed proxy cannot name the host
func TestForwardedHostCountsOnlyFromATrustedProxy(t *testing.T) {
	f := newAuthzFixture(t)
	s := f.server
	s.config.TrustedProxies = []string{"127.0.0.1", "10.89.0.0/24"}
	forwarded := map[string]string{"X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "https"}
	cases := []struct {
		name, remote, want string
	}{
		{"a client on the internet keeps the host it connected to", "203.0.113.9:4000", "http://backend:8080/api"},
		{"a proxy on loopback names the public host", "127.0.0.1:4000", "https://evil.example/api"},
		{"a proxy inside a listed network names the public host", "10.89.0.7:4000", "https://evil.example/api"},
	}
	for _, tc := range cases {
		if got := s.configuredPublicAPIURL(requestFrom(tc.remote, forwarded)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
