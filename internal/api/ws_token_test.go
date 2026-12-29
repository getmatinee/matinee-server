// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the admin socket opens with the token from the query or a subprotocol entry, answering the latter in kind

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestAdminWSAcceptsTokenAsSubprotocol(t *testing.T) {
	f := newAuthzFixture(t)
	srv := httptest.NewServer(f.server.router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws/alerts"

	cases := []struct {
		name         string
		url          string
		subprotocols []string
		wantStatus   int
		wantProtocol string
	}{
		{"the query form still opens the socket", wsURL + "?token=" + f.adminToken, nil, http.StatusSwitchingProtocols, ""},
		{"the subprotocol form opens the socket and selects matinee", wsURL, []string{wsTokenSubprotocol, wsTokenProtocolPrefix + f.adminToken}, http.StatusSwitchingProtocols, wsTokenSubprotocol},
		{"a plain user's token is refused either way", wsURL, []string{wsTokenSubprotocol, wsTokenProtocolPrefix + f.viewerToken}, http.StatusUnauthorized, ""},
		{"no token at all is refused", wsURL, []string{wsTokenSubprotocol}, http.StatusUnauthorized, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dialer := websocket.Dialer{Subprotocols: tc.subprotocols}
			conn, resp, err := dialer.Dial(tc.url, nil)
			if resp == nil {
				t.Fatalf("dial: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("handshake answered %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != tc.wantProtocol {
				t.Errorf("selected subprotocol %q, want %q", got, tc.wantProtocol)
			}
			if conn != nil {
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Errorf("the snapshot frame did not arrive: %v", err)
				}
				conn.Close()
			}
		})
	}
}
