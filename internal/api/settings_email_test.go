// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the SMTP password secret field on the email settings endpoint

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func emailProbeFixture(t *testing.T) *authzFixture {
	t.Helper()
	f := newAuthzFixture(t)
	f.exec(`DELETE FROM app_settings WHERE key = 'email'`)
	f.server.emailSettings = settingCache[models.EmailSettings]{}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'email'`) })
	return f
}

func (f *authzFixture) putEmail(t *testing.T, body string) emailSettingsResponse {
	t.Helper()
	recorder := f.do(t, http.MethodPut, "/api/settings/email", body, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT email settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var resp emailSettingsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

func (f *authzFixture) storedSMTPPassword(t *testing.T) string {
	t.Helper()
	settings, err := f.server.fetchEmailSettingsFromDB()
	if err != nil {
		t.Fatalf("load email settings: %v", err)
	}
	return settings.SMTPPassword
}

const emailProbeBase = `"smtp_host":"mail.example.test","smtp_username":"mailer@example.test","from_email":"mailer@example.test"`

// The settings form always sends the whole blob, so a clear arrives with sending still switched on
func TestClearingThePasswordSwitchesSendingOff(t *testing.T) {
	f := emailProbeFixture(t)
	first := f.putEmail(t, `{`+emailProbeBase+`,"enabled":true,"smtp_password":"hunter2"}`)
	if !first.PasswordConfigured || !first.Enabled {
		t.Fatalf("the first save should store and enable: %+v", first)
	}

	cleared := f.putEmail(t, `{`+emailProbeBase+`,"enabled":true,"smtp_password":null}`)
	if cleared.PasswordConfigured {
		t.Error("the password survived the clear")
	}
	if cleared.Enabled {
		t.Error("sending stayed on without a password")
	}
	if stored := f.storedSMTPPassword(t); stored != "" {
		t.Errorf("stored password = %q, want empty", stored)
	}
}

// Only the missing password may degrade to switched off, every other invalid field is still refused
func TestClearingDoesNotHideOtherValidationErrors(t *testing.T) {
	f := emailProbeFixture(t)
	f.putEmail(t, `{`+emailProbeBase+`,"enabled":true,"smtp_password":"hunter2"}`)

	body := `{"smtp_host":"not a host","smtp_username":"mailer@example.test","from_email":"mailer@example.test","enabled":true,"smtp_password":null}`
	recorder := f.do(t, http.MethodPut, "/api/settings/email", body, f.adminToken, false)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("answered %d, want 400: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "host") {
		t.Errorf("the host error should be named: %s", recorder.Body.String())
	}
	if stored := f.storedSMTPPassword(t); stored == "" {
		t.Error("a refused write must not clear the password")
	}
}

func TestEmailPasswordWritesFollowTheContract(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		configured bool
		changed    bool
	}{
		{"an absent field keeps the password", `{` + emailProbeBase + `}`, true, false},
		{"an empty string keeps the password", `{` + emailProbeBase + `,"smtp_password":""}`, true, false},
		{"the read mask keeps the password", `{` + emailProbeBase + `,"smtp_password":"********"}`, true, false},
		{"a null clears the password", `{` + emailProbeBase + `,"smtp_password":null}`, false, true},
		{"a new value replaces the password", `{` + emailProbeBase + `,"smtp_password":"hunter3"}`, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := emailProbeFixture(t)
			first := f.putEmail(t, `{`+emailProbeBase+`,"smtp_password":"hunter2"}`)
			if !first.PasswordConfigured || !first.Enabled {
				t.Fatalf("the first save should store and enable: %+v", first)
			}
			before := f.storedSMTPPassword(t)
			if before == "" || strings.Contains(before, "hunter2") {
				t.Fatalf("the stored password must be encrypted, got %q", before)
			}

			resp := f.putEmail(t, tc.body)
			after := f.storedSMTPPassword(t)
			if resp.PasswordConfigured != tc.configured || (after != "") != tc.configured {
				t.Errorf("configured = %v with stored %q, want %v", resp.PasswordConfigured, after, tc.configured)
			}
			if (after != before) != tc.changed {
				t.Errorf("stored password changed = %v, want %v", after != before, tc.changed)
			}
			if resp.Enabled != tc.configured {
				t.Errorf("enabled = %v, want %v", resp.Enabled, tc.configured)
			}
		})
	}
}
