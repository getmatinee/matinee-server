// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the client log ingestion limits

package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/gin-gonic/gin"
)

func TestRateLimiterBudgetsEachKeyPerWindow(t *testing.T) {
	l := newRateLimiter(3, 50*time.Millisecond)
	for i := range 3 {
		if !l.allow("u1") {
			t.Fatalf("attempt %d refused inside the budget", i)
		}
	}
	if l.allow("u1") {
		t.Fatal("attempt above the budget was accepted")
	}
	if !l.allow("u2") {
		t.Fatal("another key shares the first key's budget")
	}
	time.Sleep(60 * time.Millisecond)
	if !l.allow("u1") {
		t.Fatal("budget did not reset after the window")
	}
}

func TestPostClientLogTruncatesAndTagsUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{}
	router := gin.New()
	router.POST("/client-logs", func(c *gin.Context) {
		c.Set("user_id", "u1")
		c.Set("username", "alice")
		server.postClientLog(c)
	})
	body := `{"message":"` + strings.Repeat("x", clientLogMaxBytes+50) + `","level":"bogus"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/client-logs", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	last := logbuffer.Snapshot(1)
	if len(last) != 1 || last[0].Level != clientLogLevelDefault || last[0].Source != "frontend" {
		t.Fatalf("unexpected entry %+v", last)
	}
	if !strings.HasPrefix(last[0].Message, "[alice] ") || len(last[0].Message) != len("[alice] ")+clientLogMaxBytes {
		t.Fatalf("message not tagged and truncated, len = %d", len(last[0].Message))
	}
	for range clientLogPerMinute {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/client-logs", bytes.NewBufferString(`{"message":"m"}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("flood was not refused, last status = %d", rec.Code)
	}
}

func TestClientBreadcrumbsWaitForTheDebugToggle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := &Server{}
	router := gin.New()
	router.POST("/client-logs", func(c *gin.Context) {
		c.Set("user_id", "breadcrumbs")
		c.Set("username", "bob")
		server.postClientLog(c)
	})
	post := func(level string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/client-logs", bytes.NewBufferString(`{"message":"back pressed","level":"`+level+`"}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post("info"); code != http.StatusNoContent {
		t.Errorf("an info breadcrumb with debug off answered %d, want it dropped", code)
	}
	if code := post("error"); code != http.StatusOK {
		t.Errorf("an error with debug off answered %d, want it kept", code)
	}
	server.debug.Store(true)
	if code := post("info"); code != http.StatusOK {
		t.Errorf("an info breadcrumb with debug on answered %d, want it kept", code)
	}
}
