// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the password length rule every place that sets a password shares

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Bcrypt counts bytes, so 36 two-byte letters fit and 37 do not, although both are short in characters
func TestPasswordLengthCountsBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		password string
		code     string
	}{
		{"seven77", ErrPasswordTooShort},
		{"eight888", ""},
		{strings.Repeat("\u00e4", 36), ""},
		{strings.Repeat("\u00e4", 37), ErrPasswordTooLong},
		{strings.Repeat("x", 73), ErrPasswordTooLong},
	}
	for _, tc := range cases {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		accepted := passwordAcceptable(c, tc.password)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(recorder.Body.Bytes(), &body)
		if accepted != (tc.code == "") || body.Code != tc.code {
			t.Errorf("%d bytes: accepted %v with code %q, want code %q", len(tc.password), accepted, body.Code, tc.code)
		}
	}
}

func TestEveryPasswordFormRefusesMoreThan72Bytes(t *testing.T) {
	f := newAuthzFixture(t)
	settings := f.server.currentServerSettings()
	settings.AllowSelfRegistration = true
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 73)
	viewer := f.viewer.String()
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		token  string
	}{
		{"first admin", http.MethodPost, "/api/auth/register", `{"username":"first","email":"first@example.test","password":"` + long + `"}`, ""},
		{"self-registration", http.MethodPost, "/api/auth/registration/complete", `{"session_id":"` + uuid.NewString() + `","first_name":"A","last_name":"B","password":"` + long + `"}`, ""},
		{"reset link", http.MethodPost, "/api/auth/password-reset/complete", `{"token":"x","password":"` + long + `"}`, ""},
		{"own password", http.MethodPut, "/api/me/password", `{"current_password":"x","new_password":"` + long + `"}`, f.viewerToken},
		{"admin creates a user", http.MethodPost, "/api/admin/users", `{"username":"created","email":"created@example.test","password":"` + long + `"}`, f.adminToken},
		{"admin sets a password", http.MethodPut, "/api/admin/users/" + viewer + "/password", `{"new_password":"` + long + `"}`, f.adminToken},
		{"admin detaches a directory account", http.MethodPost, "/api/admin/users/" + viewer + "/detach", `{"new_password":"` + long + `"}`, f.adminToken},
	}
	for _, tc := range cases {
		resetLoginLimiter()
		recorder := f.do(t, tc.method, tc.path, tc.body, tc.token, false)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(recorder.Body.Bytes(), &body)
		if recorder.Code != http.StatusBadRequest || body.Code != ErrPasswordTooLong {
			t.Errorf("%s answered %d %s, want 400 with %s", tc.name, recorder.Code, recorder.Body.String(), ErrPasswordTooLong)
		}
	}
}
