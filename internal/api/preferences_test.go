// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the per-user playback preferences

package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Two quick toggles from two screens each send only their own field, so neither may reset the other
func TestAPreferenceSaveChangesOnlyTheFieldsItCarries(t *testing.T) {
	f := newAuthzFixture(t)
	put := func(body string) userPreferences {
		t.Helper()
		recorder := f.do(t, http.MethodPut, "/api/me/preferences", body, f.viewerToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("PUT %s answered %d: %s", body, recorder.Code, recorder.Body.String())
		}
		var prefs userPreferences
		if err := json.Unmarshal(recorder.Body.Bytes(), &prefs); err != nil {
			t.Fatal(err)
		}
		return prefs
	}
	put(`{"autoplay_next": false, "autoplay_countdown_seconds": 30}`)
	prefs := put(`{"auto_skip_intro": true}`)
	if prefs.AutoplayNext || prefs.AutoplayCountdownSeconds != 30 || !prefs.AutoSkipIntro {
		t.Errorf("preferences = %+v, want autoplay off, a 30 second countdown and auto skip on", prefs)
	}
}

// The default has to stay legible on a bright scene, and only the named choices every client can draw are accepted
func TestSubtitleAppearanceIsANamedChoice(t *testing.T) {
	f := newAuthzFixture(t)
	get := func() userPreferences {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/me/preferences", "", f.viewerToken, false)
		var prefs userPreferences
		if err := json.Unmarshal(recorder.Body.Bytes(), &prefs); err != nil {
			t.Fatal(err)
		}
		return prefs
	}
	if prefs := get(); prefs.SubtitleSize != "medium" || prefs.SubtitleColor != "white" || prefs.SubtitleBackground != "translucent" {
		t.Errorf("a new account reads %+v, want medium white text on a translucent box", prefs)
	}

	cases := []struct {
		name string
		body string
		code int
	}{
		{"a known size is stored", `{"subtitle_size": "extra_large"}`, http.StatusOK},
		{"a known colour is stored", `{"subtitle_color": "yellow"}`, http.StatusOK},
		{"a known background is stored", `{"subtitle_background": "outline"}`, http.StatusOK},
		{"a free value is refused", `{"subtitle_color": "#ff00ff"}`, http.StatusBadRequest},
		{"an unknown size is refused", `{"subtitle_size": "huge"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		if code := f.do(t, http.MethodPut, "/api/me/preferences", tc.body, f.viewerToken, false).Code; code != tc.code {
			t.Errorf("%s: answered %d, want %d", tc.name, code, tc.code)
		}
	}
	if prefs := get(); prefs.SubtitleSize != "extra_large" || prefs.SubtitleColor != "yellow" || prefs.SubtitleBackground != "outline" || !prefs.AutoplayNext {
		t.Errorf("after the saves the account reads %+v", prefs)
	}

	f.exec(`UPDATE users SET subtitle_color = 'magenta' WHERE id = $1`, f.viewer)
	if prefs := get(); prefs.SubtitleColor != "white" {
		t.Errorf("a stored value no client knows reads %q, want the default", prefs.SubtitleColor)
	}
}
