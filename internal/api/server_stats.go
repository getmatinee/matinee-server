// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin server-stats endpoint for uptime, active streams, CPU and memory

package api

import (
	"time"

	"github.com/getmatinee/matinee-server/internal/sysstats"
	"github.com/gin-gonic/gin"
)

// Builds the snapshot served over REST and pushed on the insights websocket
func (s *Server) collectServerStats() gin.H {
	uptime := int64(time.Since(s.startedAt).Seconds())
	// Same definition as the ws/insights feed so badge and panel agree
	active := s.countActiveStreams()

	resp := gin.H{
		"uptime_seconds":  uptime,
		"active_streams":  active,
		"cpu_percent":     nil,
		"memory_used_mb":  nil,
		"memory_total_mb": nil,
	}

	if cpu, ok := sysstats.CPUPercent(); ok {
		resp["cpu_percent"] = cpu
	}
	if mem, ok := sysstats.Memory(); ok {
		resp["memory_used_mb"] = mem.UsedMB
		resp["memory_total_mb"] = mem.TotalMB
	}
	return resp
}
