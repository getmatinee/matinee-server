// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin log websocket and client-side log ingestion endpoints

package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func (s *Server) wsLogs(c *gin.Context) {
	conn, ok := s.upgradeAdminWS(c)
	if !ok {
		return
	}
	defer conn.Close()

	snapshot, _ := json.Marshal(gin.H{
		"type":    "snapshot",
		"entries": logbuffer.Snapshot(2000),
	})
	wsWrite(conn, websocket.TextMessage, snapshot)

	sub := logbuffer.Subscribe()
	defer logbuffer.Unsubscribe(sub)

	wsPump(conn, sub, func(entry logbuffer.Entry) ([]byte, bool) {
		payload, err := json.Marshal(gin.H{"type": "log", "entry": entry})
		return payload, err == nil
	})
}

// Client log lines are capped per user and minute so one misbehaving client cannot flood the admin log
const (
	clientLogMaxBytes     = 2000
	clientLogPerMinute    = 60
	clientLogLevelDefault = "error"
)

var clientLogLimiter = newRateLimiter(clientLogPerMinute, time.Minute)

func (s *Server) postClientLog(c *gin.Context) {
	var req struct {
		Message string `json:"message"`
		Level   string `json:"level"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if req.Message == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Message required"})
		return
	}
	userID := c.GetString("user_id")
	if !clientLogLimiter.allow(userID) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many client log lines"})
		return
	}
	level := req.Level
	switch level {
	case "debug", "info", "warn", "error":
	default:
		level = clientLogLevelDefault
	}
	// Phones send these all the time, so they are only logged in debug mode
	if (level == "debug" || level == "info") && !s.debug.Load() {
		c.Status(http.StatusNoContent)
		return
	}
	msg := req.Message
	if len(msg) > clientLogMaxBytes {
		msg = msg[:clientLogMaxBytes]
	}
	logbuffer.Append(level, "frontend", "["+c.GetString("username")+"] "+msg)
	c.JSON(http.StatusOK, gin.H{"message": "logged"})
}
