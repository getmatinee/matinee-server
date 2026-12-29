// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the accounts an admin creates and for the second factor an admin removes

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAdminCreatesAnAccountWithDefaultGrantsAndAWelcomeMail(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'default-grant', 'movie')`, libraryID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	settings := f.server.currentServerSettings()
	settings.DefaultLibraryIDs = []string{libraryID.String()}
	settings.DefaultLanguage = "fr"
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}

	body := `{"username":"anna.meier","email":"anna@example.test","password":"initial-pw-1","first_name":"Anna","send_email":true}`
	recorder := f.do(t, http.MethodPost, "/api/admin/users", body, f.adminToken, false)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		ID        uuid.UUID `json:"id"`
		EmailSent bool      `json:"email_sent"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil || !created.EmailSent {
		t.Fatalf("create answer %s: %v", recorder.Body.String(), err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, created.ID) })

	var lang string
	var granted int
	_ = f.db.QueryRow(`SELECT ui_language FROM users WHERE id = $1`, created.ID).Scan(&lang)
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM library_permissions WHERE user_id = $1 AND library_id = $2`, created.ID, libraryID).Scan(&granted)
	if lang != "fr" || granted != 1 {
		t.Errorf("language %q and %d grants, want the server language and the default grant", lang, granted)
	}
	subject, text := f.lastMail(t, "anna@example.test")
	if subject != "Ton compte Matinee" || !strings.Contains(text, "anna.meier") || !resetLinkRe.MatchString(text) {
		t.Errorf("welcome mail %q is not the French one with the username and link:\n%s", subject, text)
	}

	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"a taken username is refused", `{"username":"ANNA.MEIER","email":"other@example.test","password":"initial-pw-1"}`, http.StatusConflict},
		{"a taken email is refused", `{"username":"other","email":"Anna@example.test","password":"initial-pw-1"}`, http.StatusConflict},
		{"a short password is refused", `{"username":"other","email":"other@example.test","password":"short"}`, http.StatusBadRequest},
		{"a username with spaces is refused", `{"username":"an na","email":"other@example.test","password":"initial-pw-1"}`, http.StatusBadRequest},
	} {
		if code := f.do(t, http.MethodPost, "/api/admin/users", tc.body, f.adminToken, false).Code; code != tc.want {
			t.Errorf("%s: answered %d, want %d", tc.name, code, tc.want)
		}
	}
	if code := f.do(t, http.MethodPost, "/api/admin/users", body, f.viewerToken, false).Code; code != http.StatusForbidden {
		t.Errorf("a plain user created an account with %d", code)
	}
}

func TestWelcomeMailNeedsAConfiguredSender(t *testing.T) {
	f := newAuthzFixture(t)
	body := `{"username":"anna.meier","email":"anna@example.test","password":"initial-pw-1","send_email":true}`
	if code := f.do(t, http.MethodPost, "/api/admin/users", body, f.adminToken, false).Code; code != http.StatusBadRequest {
		t.Errorf("create with mail and no sender answered %d, want 400", code)
	}
	var n int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'anna.meier'`).Scan(&n)
	if n != 0 {
		t.Error("the account was created although the mail could not be sent")
	}
}

func TestAnAccountWithoutAPasswordIsOnlyReachableThroughTheMailedLink(t *testing.T) {
	f := newAuthzFixture(t)
	create := func(body string) int {
		return f.do(t, http.MethodPost, "/api/admin/users", body, f.adminToken, false).Code
	}
	linksOffered := func() bool {
		var answer struct {
			PasswordLinks bool `json:"password_links"`
		}
		recorder := f.do(t, http.MethodGet, "/api/admin/users", "", f.adminToken, false)
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatalf("user list %d: %v", recorder.Code, err)
		}
		return answer.PasswordLinks
	}
	if linksOffered() {
		t.Error("the list offers password links without a configured sender")
	}
	f.enableMail(t)
	if !linksOffered() {
		t.Error("the list does not offer password links with a configured sender")
	}

	if code := create(`{"username":"no.link","email":"nolink@example.test"}`); code != http.StatusBadRequest {
		t.Errorf("an account with neither password nor link answered %d, want 400", code)
	}
	if code := create(`{"username":"anna.meier","email":"anna@example.test","send_email":true}`); code != http.StatusCreated {
		t.Fatalf("an account with only a link answered %d, want 201", code)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE username = 'anna.meier'`) })
	if code := f.anon(t, http.MethodPost, "/api/auth/login", `{"username":"anna.meier","password":""}`); code == http.StatusOK {
		t.Error("the empty password signs in")
	}
	_, text := f.lastMail(t, "anna@example.test")
	link := resetLinkRe.FindStringSubmatch(text)
	if link == nil {
		t.Fatalf("the welcome mail carries no link:\n%s", text)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+link[1]+`","password":"chosen-password"}`); code != http.StatusOK {
		t.Fatalf("choosing the password answered %d", code)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/login", `{"username":"anna.meier","password":"chosen-password"}`); code != http.StatusOK {
		t.Errorf("the chosen password signs in with %d, want 200", code)
	}
}

func TestAdminClearsTheSecondFactor(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`UPDATE users SET totp_secret = 'enc', totp_enabled = TRUE WHERE id = $1`, f.viewer)
	path := "/api/admin/users/" + f.viewer.String() + "/totp"
	if code := f.do(t, http.MethodDelete, path, "", f.viewerToken, false).Code; code != http.StatusForbidden {
		t.Errorf("a plain user cleared a second factor with %d", code)
	}
	if code := f.do(t, http.MethodDelete, path, "", f.adminToken, false).Code; code != http.StatusOK {
		t.Fatalf("clearing answered %d", code)
	}
	var enabled bool
	var secret *string
	_ = f.db.QueryRow(`SELECT totp_enabled, totp_secret FROM users WHERE id = $1`, f.viewer).Scan(&enabled, &secret)
	if enabled || secret != nil {
		t.Error("the second factor is still stored")
	}
	if code := f.do(t, http.MethodDelete, "/api/admin/users/"+uuid.NewString()+"/totp", "", f.adminToken, false).Code; code != http.StatusNotFound {
		t.Errorf("an unknown account answered %d, want 404", code)
	}
}
