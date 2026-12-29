// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that login writes the sign-in history and that only the owner and an admin read it

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func (f *authzFixture) signIns(t *testing.T, path, token string) (int, []signInEvent) {
	t.Helper()
	recorder := f.do(t, http.MethodGet, path, "", token, false)
	var body struct {
		Events []signInEvent `json:"events"`
	}
	if recorder.Code == http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode history: %v", err)
		}
	}
	return recorder.Code, body.Events
}

// PostgreSQL refuses broken text and longer names, so an uncut value would lose a failed sign-in from the history or the device its token
func TestClientTextIsStoredWholeCharactersOnly(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	for _, agent := range []string{strings.Repeat("x", 254) + "é and more", "Matinee\xff\xfe TV"} {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"authz-`+f.viewer.String()+`","password":"wrong"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", agent)
		f.server.router.ServeHTTP(httptest.NewRecorder(), req)
	}
	_, events := f.signIns(t, "/api/me/sign-ins", f.viewerToken)
	if len(events) != 2 {
		t.Fatalf("%d sign-ins are in the history, want both", len(events))
	}
	var agents int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM sign_in_events WHERE user_agent IN ($1, 'Matinee TV')`, strings.Repeat("x", 254)).Scan(&agents); err != nil || agents != 2 {
		t.Errorf("%d of 2 user agents are cut between characters, %v", agents, err)
	}

	recorder := f.do(t, http.MethodPost, "/api/me/devices", `{"name":"`+strings.Repeat("ü", 150)+`"}`, f.viewerToken, false)
	var device struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &device); err != nil || recorder.Code != http.StatusCreated || device.Name != strings.Repeat("ü", 100) {
		t.Errorf("a long device name answered %d with %q", recorder.Code, device.Name)
	}
	if code := f.do(t, http.MethodPost, "/api/me/devices", `{"name":" \u0000 "}`, f.viewerToken, false).Code; code != http.StatusBadRequest {
		t.Errorf("a name without any text answered %d, want 400", code)
	}
}

func TestLoginRecordsTheSignInHistory(t *testing.T) {
	f := newAuthzFixture(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	username := "authz-" + f.viewer.String()

	if code := f.anon(t, http.MethodPost, "/api/auth/login", `{"username":"`+username+`","password":"wrong"}`); code != http.StatusUnauthorized {
		t.Fatalf("wrong password answered %d", code)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/login", `{"username":"`+username+`","password":"right-password"}`); code != http.StatusOK {
		t.Fatalf("right password answered %d", code)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/login", `{"username":"no-such-user","password":"x"}`); code != http.StatusUnauthorized {
		t.Fatalf("unknown user answered %d", code)
	}

	code, events := f.signIns(t, "/api/me/sign-ins", f.viewerToken)
	if code != http.StatusOK || len(events) != 2 {
		t.Fatalf("owner history answered %d with %d events, want 2", code, len(events))
	}
	if !events[0].Succeeded || events[0].Method != signInMethodPassword || events[1].Succeeded {
		t.Errorf("history order or verdicts wrong: %+v", events)
	}

	adminPath := "/api/admin/users/" + f.viewer.String() + "/sign-ins"
	if code, events := f.signIns(t, adminPath, f.adminToken); code != http.StatusOK || len(events) != 2 {
		t.Errorf("admin history answered %d with %d events", code, len(events))
	}
	if code, _ := f.signIns(t, adminPath, f.viewerToken); code != http.StatusForbidden {
		t.Errorf("a plain user read another account's history with %d", code)
	}
	if code, events := f.signIns(t, "/api/me/sign-ins", f.adminToken); code != http.StatusOK || len(events) != 0 {
		t.Errorf("the admin's own history answered %d with %d events, want none", code, len(events))
	}
}
