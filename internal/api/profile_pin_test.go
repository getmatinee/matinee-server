// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the profile PIN and the household rules of switching accounts on one device

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/secret"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"
)

const profileTestPassword = "a-long-household-password"

// Every test gets its own address, since wrong PINs also count per address across the package
var profileTestAddress = 0

func (f *authzFixture) pinRequest(t *testing.T, method, path, body, token, remote string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	recorder := httptest.NewRecorder()
	f.server.router.ServeHTTP(recorder, req)
	return recorder
}

func (f *authzFixture) givePassword(t *testing.T, userID uuid.UUID) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(profileTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, userID, string(hash))
}

func (f *authzFixture) setPIN(t *testing.T, column string, userID uuid.UUID, pin string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET `+column+` = $2 WHERE id = $1`, userID, string(hash))
}

func nextProfileAddress() string {
	profileTestAddress++
	return fmt.Sprintf("198.51.100.%d:4000", profileTestAddress)
}

func TestSettingTheProfilePINNeedsTheOwner(t *testing.T) {
	f := newAuthzFixture(t)
	f.givePassword(t, f.viewer)
	remote := nextProfileAddress()
	put := func(body string) *httptest.ResponseRecorder {
		return f.pinRequest(t, http.MethodPut, "/api/me/profile-pin", body, f.viewerToken, remote)
	}
	cases := []struct {
		name string
		body string
		code int
	}{
		{"no password is refused", `{"pin": "1234"}`, http.StatusBadRequest},
		{"a wrong password is refused", `{"pin": "1234", "password": "guess"}`, http.StatusUnauthorized},
		{"letters are no PIN", `{"pin": "12a4", "password": "` + profileTestPassword + `"}`, http.StatusBadRequest},
		{"three digits are too few", `{"pin": "123", "password": "` + profileTestPassword + `"}`, http.StatusBadRequest},
		{"the owner sets it", `{"pin": "1234", "password": "` + profileTestPassword + `"}`, http.StatusOK},
	}
	for _, tc := range cases {
		if got := put(tc.body).Code; got != tc.code {
			t.Errorf("%s: answered %d, want %d", tc.name, got, tc.code)
		}
	}
	account := f.pinRequest(t, http.MethodGet, "/api/me/account", "", f.viewerToken, remote)
	var body struct {
		ProfilePINSet bool   `json:"profile_pin_set"`
		DisplayName   string `json:"display_name"`
	}
	if err := json.Unmarshal(account.Body.Bytes(), &body); err != nil || !body.ProfilePINSet || body.DisplayName == "" {
		t.Errorf("the account reads %s", account.Body.String())
	}

	if got := f.do(t, http.MethodPut, "/api/me/profile-pin", `{"pin": "4321", "password": "`+profileTestPassword+`"}`, f.viewerToken, true).Code; got != http.StatusForbidden {
		t.Errorf("Kids mode changed the PIN, answered %d", got)
	}
	if got := f.pinRequest(t, http.MethodDelete, "/api/me/profile-pin", `{"password": "guess"}`, f.viewerToken, remote).Code; got != http.StatusUnauthorized {
		t.Errorf("removing with a wrong password answered %d", got)
	}
	if got := f.pinRequest(t, http.MethodDelete, "/api/me/profile-pin", `{"password": "`+profileTestPassword+`"}`, f.viewerToken, remote).Code; got != http.StatusOK {
		t.Errorf("removing with the password answered %d", got)
	}
}

func TestTheProfilePINAsksForTheSecondFactorWhenItIsOn(t *testing.T) {
	f := newAuthzFixture(t)
	f.givePassword(t, f.viewer)
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "Matinee", AccountName: "viewer"})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := secret.Seal(key.Secret(), f.server.config.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET totp_enabled = TRUE, totp_secret = $2 WHERE id = $1`, f.viewer, sealed)
	remote := nextProfileAddress()
	withoutCode := f.pinRequest(t, http.MethodPut, "/api/me/profile-pin", `{"pin": "1234", "password": "`+profileTestPassword+`"}`, f.viewerToken, remote)
	if withoutCode.Code != http.StatusUnauthorized || !strings.Contains(withoutCode.Body.String(), "two_factor_required") {
		t.Errorf("without the code it answered %d: %s", withoutCode.Code, withoutCode.Body.String())
	}
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	withCode := f.pinRequest(t, http.MethodPut, "/api/me/profile-pin", `{"pin": "1234", "password": "`+profileTestPassword+`", "totp_code": "`+code+`"}`, f.viewerToken, remote)
	if withCode.Code != http.StatusOK {
		t.Errorf("with the code it answered %d: %s", withCode.Code, withCode.Body.String())
	}
}

type household struct {
	f                    *authzFixture
	device               string
	parent, other, child uuid.UUID
	tokens               map[uuid.UUID]string
}

// One parent with a kids exit PIN, another adult with a profile PIN and a child with neither, all signed in on one TV
func newHousehold(t *testing.T) *household {
	t.Helper()
	f := newAuthzFixture(t)
	h := &household{f: f, device: webDevicePrefix + uuid.NewString(), parent: f.admin, other: f.viewer, child: uuid.New(), tokens: map[uuid.UUID]string{}}
	f.exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`, h.child, "child-"+h.child.String(), h.child.String()+"@example.test")
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, h.child) })
	f.exec(`UPDATE users SET kids_profile_enabled = TRUE WHERE id = $1`, h.parent)
	f.setPIN(t, "kids_pin_hash", h.parent, "1111")
	f.setPIN(t, "profile_pin_hash", h.other, "2222")
	for _, account := range []uuid.UUID{h.parent, h.other, h.child} {
		_, token, err := mintDeviceToken(t.Context(), f.db, account, "Living room TV", "", h.device)
		if err != nil {
			t.Fatal(err)
		}
		h.tokens[account] = token
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM device_kids_mode WHERE device_id = $1`, h.device) })
	return h
}

func (h *household) kidsMode(account uuid.UUID) {
	h.f.exec(`INSERT INTO device_kids_mode (device_id, user_id, active) VALUES ($1, $2, TRUE)`, h.device, account)
}

func (h *household) unlock(t *testing.T, target, from uuid.UUID, pin, remote string) *httptest.ResponseRecorder {
	t.Helper()
	fromToken := ""
	if from != uuid.Nil {
		fromToken = h.tokens[from]
	}
	return h.f.pinRequest(t, http.MethodPost, "/api/me/profile/unlock",
		`{"pin": "`+pin+`", "from_token": "`+fromToken+`"}`, h.tokens[target], remote)
}

func TestSwitchingAccountsFollowsTheHouseholdRules(t *testing.T) {
	type step struct {
		name     string
		kidsMode []string
		target   string
		from     string
		pin      string
		code     int
	}
	steps := []step{
		{"an account without a PIN opens directly", nil, "child", "parent", "", http.StatusOK},
		{"an account with a PIN asks for it", nil, "other", "parent", "", http.StatusUnauthorized},
		{"its own PIN opens it", nil, "other", "parent", "2222", http.StatusOK},
		{"another account's kids PIN does not open it", nil, "other", "parent", "1111", http.StatusUnauthorized},
		{"leaving kids mode for an account without a PIN needs the kids exit PIN", []string{"parent"}, "child", "parent", "", http.StatusUnauthorized},
		{"the kids exit PIN lets the switch through", []string{"parent"}, "child", "parent", "1111", http.StatusOK},
		{"the target's own PIN also leaves kids mode", []string{"parent"}, "other", "parent", "2222", http.StatusOK},
		{"the leaving account's exit PIN also opens a locked target", []string{"parent"}, "other", "parent", "1111", http.StatusOK},
		{"a restarted app that names no account still needs a PIN", []string{"parent"}, "child", "", "", http.StatusUnauthorized},
		{"entering an account in kids mode needs nothing", []string{"other"}, "other", "child", "", http.StatusOK},
		{"leaving a plain account for a plain one needs nothing", []string{"parent"}, "child", "other", "", http.StatusOK},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			names := map[string]uuid.UUID{"parent": h.parent, "other": h.other, "child": h.child, "": uuid.Nil}
			for _, account := range tc.kidsMode {
				h.kidsMode(names[account])
			}
			recorder := h.unlock(t, names[tc.target], names[tc.from], tc.pin, nextProfileAddress())
			if recorder.Code != tc.code {
				t.Errorf("answered %d, want %d: %s", recorder.Code, tc.code, recorder.Body.String())
			}
		})
	}
}

func TestATokenFromAnotherDeviceDoesNotNameTheLeavingAccount(t *testing.T) {
	h := newHousehold(t)
	h.kidsMode(h.parent)
	_, elsewhere, err := mintDeviceToken(t.Context(), h.f.db, h.other, "Phone", "", webDevicePrefix+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	recorder := h.f.pinRequest(t, http.MethodPost, "/api/me/profile/unlock", `{"from_token": "`+elsewhere+`"}`, h.tokens[h.child], nextProfileAddress())
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "kids_exit_pin") {
		t.Errorf("a token of another device let the TV leave kids mode: %d %s", recorder.Code, recorder.Body.String())
	}
}

// The count lives on the server, so a fresh app or another address gets no new tries
func TestWrongPINsLockTheAccountOnTheServer(t *testing.T) {
	h := newHousehold(t)
	for i := range 5 {
		if got := h.unlock(t, h.other, h.parent, "9999", nextProfileAddress()).Code; got != http.StatusUnauthorized {
			t.Fatalf("wrong PIN %d answered %d", i+1, got)
		}
	}
	locked := h.unlock(t, h.other, h.parent, "2222", nextProfileAddress())
	if locked.Code != http.StatusTooManyRequests || !strings.Contains(locked.Body.String(), ErrTooManyAttempts) {
		t.Errorf("the right PIN after five wrong ones answered %d: %s", locked.Code, locked.Body.String())
	}
	if got := h.unlock(t, h.child, h.parent, "", nextProfileAddress()).Code; got != http.StatusOK {
		t.Errorf("the lock of one account reached another, answered %d", got)
	}
}

func TestARevokedProfileIsRefused(t *testing.T) {
	h := newHousehold(t)
	h.f.exec(`DELETE FROM device_tokens WHERE user_id = $1 AND device_id = $2`, h.child, h.device)
	if got := h.unlock(t, h.child, h.parent, "", nextProfileAddress()).Code; got != http.StatusUnauthorized {
		t.Errorf("a revoked device token answered %d, want 401", got)
	}
}
