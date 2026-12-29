// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Shared admin websocket plumbing, from the broadcast hub and token handshake to the pump and origin check

package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const (
	wsWriteWait    = 10 * time.Second
	wsPingInterval = 30 * time.Second
	wsPongWait     = 75 * time.Second
)

type wsHub struct {
	mu     sync.Mutex
	subs   map[chan []byte]struct{}
	buffer int
}

func newWSHub(buffer int) *wsHub {
	return &wsHub{subs: map[chan []byte]struct{}{}, buffer: buffer}
}

func (h *wsHub) subscribe() chan []byte {
	ch := make(chan []byte, h.buffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *wsHub) unsubscribe(ch chan []byte) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *wsHub) empty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs) == 0
}

func (h *wsHub) publish(payload []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- payload:
		default:
		}
	}
}

// Offered next to the token entry and selected in return, so the browser accepts the handshake
const wsTokenSubprotocol = "matinee"

// Sec-WebSocket-Protocol is the only header a browser WebSocket lets a client set
const wsTokenProtocolPrefix = "token."

func wsTokenFromSubprotocols(r *http.Request) string {
	for _, proto := range websocket.Subprotocols(r) {
		if after, ok := strings.CutPrefix(proto, wsTokenProtocolPrefix); ok {
			return after
		}
	}
	return ""
}

// Takes the token from the query, a bearer header or a subprotocol entry, and answers the last with the matinee subprotocol
func (s *Server) upgradeAdminWS(c *gin.Context) (*websocket.Conn, bool) {
	token := bearerToken(c)
	var responseHeader http.Header
	if token == "" {
		if token = wsTokenFromSubprotocols(c.Request); token != "" && slices.Contains(websocket.Subprotocols(c.Request), wsTokenSubprotocol) {
			// The canonical key is what the upgrader reads to select the subprotocol, so Set it rather than spelling the key out
			responseHeader = http.Header{}
			responseHeader.Set("Sec-WebSocket-Protocol", wsTokenSubprotocol)
		}
	}
	if !s.authenticateAdminToken(c, token) {
		return nil, false
	}
	conn, err := s.wsUpgrader().Upgrade(c.Writer, c.Request, responseHeader)
	if err != nil {
		return nil, false
	}
	return conn, true
}

func wsWrite(conn *websocket.Conn, messageType int, payload []byte) bool {
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return conn.WriteMessage(messageType, payload) == nil
}

func wsPump[T any](conn *websocket.Conn, sub <-chan T, frame func(T) ([]byte, bool)) {
	done := make(chan struct{})
	go wsReadLoop(conn, done)

	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if !wsWrite(conn, websocket.PingMessage, nil) {
				return
			}
		case msg, ok := <-sub:
			if !ok {
				return
			}
			payload, ok := frame(msg)
			if !ok {
				continue
			}
			if !wsWrite(conn, websocket.TextMessage, payload) {
				return
			}
		}
	}
}

func wsReadLoop(conn *websocket.Conn, done chan struct{}) {
	defer close(done)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (s *Server) wsUpgrader() *websocket.Upgrader {
	return &websocket.Upgrader{CheckOrigin: s.wsOriginAllowed}
}

// Mirrors the CORS policy. Without an Origin header the caller is not a browser, and a wildcard CORS_ORIGIN admits every origin
func (s *Server) wsOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || s.config == nil || len(s.config.CORSOrigins) == 0 {
		return true
	}
	if origin == "capacitor://localhost" || origin == "http://localhost" || origin == "https://localhost" {
		return true
	}
	if u, err := url.Parse(origin); err == nil && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, allowed := range s.config.CORSOrigins {
		if strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}
