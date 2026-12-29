// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the kids profile PIN as a secret field and the kids limits the account carries

package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

func (f *authzFixture) putKids(t *testing.T, body string) (int, kidsSettingsResponse) {
	t.Helper()
	recorder := f.do(t, http.MethodPut, "/api/me/kids", body, f.adminToken, false)
	var resp kidsSettingsResponse
	if recorder.Code == http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}
	return recorder.Code, resp
}

func TestKidsPinWritesFollowTheContract(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		pinSet bool
	}{
		{"an absent field keeps the PIN", `{"library_ids":[]}`, true},
		{"an empty string keeps the PIN", `{"pin":"","library_ids":[]}`, true},
		{"a null clears the PIN", `{"pin":null,"library_ids":[]}`, false},
		{"a new value replaces the PIN", `{"pin":"5678","library_ids":[]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			if code, resp := f.putKids(t, `{"pin":"1234","library_ids":[]}`); code != http.StatusOK || !resp.PinSet {
				t.Fatalf("setting a PIN answered %d with %+v", code, resp)
			}
			code, resp := f.putKids(t, tc.body)
			if code != http.StatusOK || resp.PinSet != tc.pinSet {
				t.Errorf("answered %d with pin_set=%v, want %v", code, resp.PinSet, tc.pinSet)
			}
		})
	}
}

// Clearing the PIN while parent mode stays on would leave a profile nobody can exit
func TestKidsPinClearRefusedWithParentModeOn(t *testing.T) {
	f := newAuthzFixture(t)
	if code, _ := f.putKids(t, `{"pin":"1234","kids_profile_enabled":true,"library_ids":[]}`); code != http.StatusOK {
		t.Fatalf("enabling parent mode answered %d", code)
	}
	if code, _ := f.putKids(t, `{"pin":null,"kids_profile_enabled":true,"library_ids":[]}`); code != http.StatusBadRequest {
		t.Errorf("clearing the PIN with parent mode on answered %d, want 400", code)
	}
	if code, _ := f.putKids(t, `{"pin":"12","library_ids":[]}`); code != http.StatusBadRequest {
		t.Errorf("a short PIN answered %d, want 400", code)
	}
}

func TestAccountCarriesKidsLimitsEvenInKidsMode(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, false)
	account := func(kids bool) map[string]json.RawMessage {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/me/account", "", f.adminToken, kids)
		if recorder.Code != http.StatusOK {
			t.Fatalf("account answered %d", recorder.Code)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode account: %v", err)
		}
		return body
	}
	if _, ok := account(false)["kids_max_age"]; ok {
		t.Errorf("an account without a kids profile sent kids_max_age")
	}
	if code, _ := f.putKids(t, `{"pin":"1234","kids_profile_enabled":true,"max_age":12,"library_ids":["`+library.String()+`"]}`); code != http.StatusOK {
		t.Fatalf("enabling the kids profile answered %d", code)
	}
	if recorder := f.do(t, http.MethodGet, "/api/me/kids", "", f.adminToken, true); recorder.Code != http.StatusForbidden {
		t.Fatalf("kids settings in kids mode answered %d, want 403", recorder.Code)
	}
	body := account(true)
	if string(body["kids_max_age"]) != "12" {
		t.Errorf("kids_max_age = %s, want 12", body["kids_max_age"])
	}
	if want := `["` + library.String() + `"]`; string(body["kids_library_ids"]) != want {
		t.Errorf("kids_library_ids = %s, want %s", body["kids_library_ids"], want)
	}
}

func TestKidsModeOfOneAccountLeavesAnotherAccountOnTheDeviceAlone(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`DELETE FROM device_kids_mode WHERE user_id = $1`, f.viewer)
	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{
		{"the account that switched kids mode on stays locked", f.adminToken, http.StatusForbidden},
		{"another account on the same device is not locked", f.viewerToken, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if recorder := f.do(t, http.MethodGet, "/api/me/kids", "", tc.token, true); recorder.Code != tc.want {
				t.Errorf("kids settings answered %d, want %d", recorder.Code, tc.want)
			}
		})
	}
}
