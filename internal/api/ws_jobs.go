// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Websocket hub broadcasting library job updates to connected admins

package api

import (
	"encoding/json"
	"maps"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

const jobWSSendBuffer = 32

func (s *Server) wsJobs(c *gin.Context) {
	conn, ok := s.upgradeAdminWS(c)
	if !ok {
		return
	}
	defer conn.Close()

	jobs, _ := s.fetchAllJobs(50, "")
	snapshot, _ := json.Marshal(gin.H{"type": "snapshot", "jobs": jobs})
	schedules, _ := json.Marshal(s.schedulesEvent())
	if !wsWrite(conn, websocket.TextMessage, snapshot) || !wsWrite(conn, websocket.TextMessage, schedules) {
		return
	}

	sub := s.jobHub.subscribe()
	defer s.jobHub.unsubscribe(sub)
	wsPump(conn, sub, func(payload []byte) ([]byte, bool) {
		return payload, true
	})
}

func (s *Server) broadcastEvent(kind string, fields gin.H) {
	if s.jobHub == nil {
		return
	}
	event := gin.H{"type": kind}
	maps.Copy(event, fields)
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	s.jobHub.publish(payload)
}

func (s *Server) fetchAllJobs(limit int, status string) ([]models.LibraryJob, error) {
	query := `SELECT ` + scanner.JobColumns + ` FROM ` + scanner.JobTables
	var args []any
	if status != "" {
		query += " WHERE j.status = $1"
		args = append(args, status)
		query += " ORDER BY j.created_at DESC LIMIT $2"
		args = append(args, limit)
	} else {
		query += " ORDER BY j.created_at DESC LIMIT $1"
		args = append(args, limit)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []models.LibraryJob
	for rows.Next() {
		job, err := scanner.ScanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}
