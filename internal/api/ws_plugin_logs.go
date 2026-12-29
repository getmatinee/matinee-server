// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-plugin log websocket

package api

import (
	"encoding/json"
	"strings"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func (s *Server) wsPluginLogs(c *gin.Context) {
	pluginID := c.Param("pluginId")
	conn, ok := s.upgradeAdminWS(c)
	if !ok {
		return
	}
	defer conn.Close()

	lines := s.plugins.Logs(pluginID)
	if lines == nil {
		lines = []plugins.LogLine{}
	}
	snapshot, _ := json.Marshal(gin.H{"type": "snapshot", "lines": lines})
	wsWrite(conn, websocket.TextMessage, snapshot)

	sub := logbuffer.Subscribe()
	defer logbuffer.Unsubscribe(sub)

	prefix := "plugin[" + pluginID + "]: "
	wsPump(conn, sub, func(entry logbuffer.Entry) ([]byte, bool) {
		if entry.Source != "plugin" || !strings.HasPrefix(entry.Message, prefix) {
			return nil, false
		}
		payload, err := json.Marshal(gin.H{"type": "log", "timestamp": entry.Timestamp, "line": strings.TrimPrefix(entry.Message, prefix)})
		return payload, err == nil
	})
}
