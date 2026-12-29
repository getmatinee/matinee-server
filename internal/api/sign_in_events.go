// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sign-in history per account, written by the login endpoint and read by the owner and administrators

package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	signInMethodPassword  = "password"
	signInMethodTOTP      = "totp"
	signInMethodDirectory = "directory"
	signInHistoryOwner    = 20
	signInHistoryAdmin    = 50
)

func (s *Server) recordSignIn(c *gin.Context, userID uuid.UUID, method string, succeeded bool) {
	_, _ = s.db.Exec(`
		INSERT INTO sign_in_events (user_id, succeeded, method, ip, user_agent) VALUES ($1, $2, $3, $4, $5)
	`, userID, succeeded, method, c.ClientIP(), trimTo(c.Request.UserAgent(), 255))
}

type signInEvent struct {
	Succeeded bool      `json:"succeeded"`
	Method    string    `json:"method"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	Device    string    `json:"device"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) signInHistory(userID uuid.UUID, limit int) ([]signInEvent, error) {
	rows, err := s.db.Query(`
		SELECT succeeded, method, ip, user_agent, created_at
		FROM sign_in_events WHERE user_id = $1
		ORDER BY created_at DESC LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []signInEvent{}
	for rows.Next() {
		var e signInEvent
		if err := rows.Scan(&e.Succeeded, &e.Method, &e.IP, &e.UserAgent, &e.CreatedAt); err != nil {
			s.logDebug("sign-in history: skipped a row that failed to scan: %v", err)
			continue
		}
		e.Device = describeDevice(deviceIdentity{UserAgent: e.UserAgent}).Label
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *Server) listMySignIns(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	s.writeSignInHistory(c, userID, signInHistoryOwner)
}

func (s *Server) listAdminUserSignIns(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	s.writeSignInHistory(c, id, signInHistoryAdmin)
}

func (s *Server) writeSignInHistory(c *gin.Context, userID uuid.UUID, limit int) {
	events, err := s.signInHistory(userID, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read the sign-in history"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": events})
}
