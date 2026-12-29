// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the shared JSON binding refusal and the field-specific messages

package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func postJSON(t *testing.T, path, body string, handler func(*gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return recorder
}

func TestBindRefusalHidesValidatorInternals(t *testing.T) {
	server := &Server{}
	recorder := postJSON(t, "/api/auth/registration/verify-pin", `{"pin":`, server.registrationVerifyPin)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("malformed body answered %d: %s", recorder.Code, recorder.Body.String())
	}
	got := recorder.Body.String()
	if got != `{"error":"Invalid request body"}` {
		t.Errorf("refusal body %q, want the generic instruction", got)
	}
	if strings.Contains(got, "Field validation") {
		t.Errorf("refusal leaks validator internals: %q", got)
	}
}

func TestLoginRefusesEmptyCredentialsWithPlainInstruction(t *testing.T) {
	server := &Server{}
	recorder := postJSON(t, "/api/auth/login", `{"username":"  ","password":""}`, server.login)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("empty credentials answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); got != `{"error":"Enter your username and password"}` {
		t.Errorf("refusal body %q, want the plain instruction", got)
	}
}

func TestRegistrationCompleteRefusesShortPasswordBeforeSessionLookup(t *testing.T) {
	db := dbtest.Open(t)
	server := &Server{db: db}
	settings := defaultServerSettings()
	settings.AllowSelfRegistration = true
	if err := server.persistServerSettings(settings); err != nil {
		t.Fatalf("persist server settings: %v", err)
	}
	body := `{"session_id":"` + uuid.NewString() + `","first_name":"Test","last_name":"User","password":"short"}`
	recorder := postJSON(t, "/api/auth/register/complete", body, server.registrationComplete)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("short password answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); got != `{"code":"errors.passwordTooShort","error":"The password needs at least 8 characters"}` {
		t.Errorf("refusal body %q, want the password instruction", got)
	}
}
