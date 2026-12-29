// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin alert websocket for curated admin-actionable log events

package api

import (
	"encoding/json"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// Sends the problems and the last 5 minutes of alerts on connect, so a reload or reconnect catches up
func (s *Server) wsAlerts(c *gin.Context) {
	conn, ok := s.upgradeAdminWS(c)
	if !ok {
		return
	}
	defer conn.Close()

	problems := problemFeed.subscribe()
	defer problemFeed.unsubscribe(problems)
	sub := logbuffer.SubscribeAlerts()
	defer logbuffer.UnsubscribeAlerts(sub)

	if !wsWrite(conn, websocket.TextMessage, s.problemsFrame()) {
		return
	}
	if snapshot, err := json.Marshal(gin.H{"type": "snapshot", "entries": logbuffer.RecentAlerts(5 * time.Minute)}); err == nil {
		wsWrite(conn, websocket.TextMessage, snapshot)
	}

	// The pump reads one channel, so alerts and problem changes are merged into frames here
	frames := make(chan []byte, 8)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			var frame []byte
			select {
			case <-stop:
				return
			case entry, ok := <-sub:
				if !ok {
					return
				}
				payload, err := json.Marshal(gin.H{"type": "alert", "entry": entry})
				if err != nil {
					continue
				}
				frame = payload
			case frame = <-problems:
			}
			select {
			case frames <- frame:
			case <-stop:
				return
			}
		}
	}()
	wsPump(conn, frames, func(frame []byte) ([]byte, bool) { return frame, true })
}
