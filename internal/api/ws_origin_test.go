// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the WebSocket origin check

package api

import (
	"net/http/httptest"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
)

func TestWSOriginMirrorsCORSPolicy(t *testing.T) {
	films := []string{"https://films.example"}
	cases := []struct {
		name   string
		cors   []string
		origin string
		host   string
		want   bool
	}{
		{"no origin header is not a browser", films, "", "films.example", true},
		{"wildcard admits everyone", nil, "https://evil.example", "films.example", true},
		{"configured origin", []string{"https://films.example", "https://tv.example"}, "https://tv.example", "api.example", true},
		{"same host as the request", films, "https://api.example", "api.example", true},
		{"capacitor shell", films, "capacitor://localhost", "api.example", true},
		{"foreign origin refused", films, "https://evil.example", "api.example", false},
	}
	for _, tc := range cases {
		server := &Server{config: &config.Config{CORSOrigins: tc.cors}}
		req := httptest.NewRequest("GET", "http://"+tc.host+"/api/ws/jobs", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if got := server.wsOriginAllowed(req); got != tc.want {
			t.Errorf("%s: allowed = %v", tc.name, got)
		}
	}
}
