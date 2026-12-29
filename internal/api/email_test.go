// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the shared email rule, the initial-admin registration it guards and the case-insensitive duplicate checks

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestNormalizeEmail(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{"a plain address survives untouched", "admin@example.com", "admin@example.com", true},
		{"surrounding whitespace is trimmed", "  admin@example.com ", "admin@example.com", true},
		{"a self-hosted address without a TLD is allowed", "admin@localhost", "admin@localhost", true},
		{"case is preserved", "Admin@Example.COM", "Admin@Example.COM", true},
		{"a bare word is refused", "admin", "", false},
		{"an empty value is refused", "   ", "", false},
		{"a display-name form is refused", "Admin <admin@example.com>", "", false},
		{"a space inside the address is refused", "admin @example.com", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := normalizeEmail(tc.raw)
			if ok != tc.ok || got != tc.want {
				t.Errorf("normalizeEmail(%q) = %q, %v, want %q, %v", tc.raw, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// Registration only exists while no admin does, and the PostgreSQL test database is shared
func registerAs(t *testing.T, s *Server, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(encoded))
	c.Request.Header.Set("Content-Type", "application/json")
	s.register(c)
	return recorder
}

func TestInitialAdminRegistrationAcceptsRealWorldEmails(t *testing.T) {
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)
	server := &Server{db: db, config: &config.Config{JWTSecret: "email-test-secret"}}

	if _, err := db.Exec(`DELETE FROM users WHERE is_admin = TRUE`); err != nil {
		t.Fatalf("clear admins: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE username LIKE 'email-test-%'`) })

	refused := []struct {
		name  string
		email string
	}{
		{"a bare word", "admin"},
		{"an empty address", "  "},
	}
	for _, tc := range refused {
		recorder := registerAs(t, server, map[string]string{
			"username": "email-test-admin", "email": tc.email, "password": "testpass123",
		})
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s answered %d: %s", tc.name, recorder.Code, recorder.Body.String())
		}
		var answer struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatalf("decode refusal: %v", err)
		}
		if answer.Error != "Enter a valid email address" {
			t.Errorf("%s was refused with %q, want the plain instruction", tc.name, answer.Error)
		}
	}

	// Padded pastes and self-hosted addresses without a TLD have to pass on a fresh install
	recorder := registerAs(t, server, map[string]string{
		"username": "email-test-admin", "email": "  email-test-admin@localhost ", "password": "testpass123",
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("registration answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var stored string
	if err := db.QueryRow(`SELECT email FROM users WHERE username = 'email-test-admin'`).Scan(&stored); err != nil {
		t.Fatalf("read the created admin: %v", err)
	}
	if stored != "email-test-admin@localhost" {
		t.Errorf("stored email %q, want the trimmed address", stored)
	}
}

// Login matches emails case-insensitively, so the duplicate checks must too
func TestEmailDuplicateCheckIgnoresCase(t *testing.T) {
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)
	server := &Server{db: db}

	first, second := uuid.New(), uuid.New()
	for _, u := range []struct {
		id    uuid.UUID
		email string
	}{{first, "Email-Case@Example.com"}, {second, "email-case-other@example.com"}} {
		if _, err := db.Exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
			u.id, "email-case-"+u.id.String(), u.email); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE username LIKE 'email-case-%'`) })

	body, _ := json.Marshal(map[string]any{"email": "email-case@example.COM", "ui_language": "en", "ui_theme": "dark"})
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPut, "/api/me/account", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user_id", second.String())
	server.updateMeAccount(c)

	if recorder.Code != http.StatusConflict {
		t.Errorf("taking another user's email in different case answered %d, want %d: %s",
			recorder.Code, http.StatusConflict, recorder.Body.String())
	}
}
