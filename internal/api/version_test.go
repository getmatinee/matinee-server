// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the API level range that installed clients check before they sign in

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestVersionAnswersTheClientLevelRange(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	(&Server{}).apiVersion(c)
	var answer map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatalf("version answer %q: %v", recorder.Body.String(), err)
	}
	level, ok := answer["api_version"].(float64)
	if !ok || level != APILevel {
		t.Fatalf("api_version = %v, want %d", answer["api_version"], APILevel)
	}
	floor, ok := answer["min_api_version"].(float64)
	if !ok {
		t.Fatalf("min_api_version missing from %s", recorder.Body.String())
	}
	if floor > level || floor < 1 {
		t.Fatalf("min_api_version = %v, outside 1..%v", floor, level)
	}
	if floor != APILevel {
		t.Fatalf("min_api_version = %v, want %d until the server drops a client level", floor, APILevel)
	}
}
