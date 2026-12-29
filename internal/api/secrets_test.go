// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the secret masking and preservation helpers

package api

import (
	"encoding/json"
	"testing"
)

func TestResolveSecretField(t *testing.T) {
	existing := "my-real-secret-key"
	empty, masked, partial, fresh := "", secretMask, "42****************************ey", "brand-new-key"
	cases := []struct {
		name      string
		present   bool
		submitted *string
		want      string
	}{
		{"an absent field keeps the stored value", false, nil, existing},
		{"a null clears the stored value", true, nil, ""},
		{"an empty string keeps the stored value", true, &empty, existing},
		{"the read mask keeps the stored value", true, &masked, existing},
		{"a partial mask is a value, not the read mask", true, &partial, partial},
		{"a new value replaces the stored one", true, &fresh, fresh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveSecretField(tc.present, tc.submitted, existing); got != tc.want {
				t.Errorf("resolveSecretField = %q, want %q", got, tc.want)
			}
		})
	}
}

// The presence struct is what tells a null from a field the client never sent
func TestSecretFieldTellsNullFromAbsent(t *testing.T) {
	var body struct {
		Key secretField `json:"key"`
	}
	if err := json.Unmarshal([]byte(`{}`), &body); err != nil || body.Key.present {
		t.Errorf("an absent field reads as present: %+v, err %v", body.Key, err)
	}
	if err := json.Unmarshal([]byte(`{"key":null}`), &body); err != nil || !body.Key.present || body.Key.value != nil {
		t.Errorf("a null does not read as a present nil: %+v, err %v", body.Key, err)
	}
	if err := json.Unmarshal([]byte(`{"key":"v"}`), &body); err != nil || !body.Key.present || body.Key.value == nil || *body.Key.value != "v" {
		t.Errorf("a string does not read back: %+v, err %v", body.Key, err)
	}
	if err := json.Unmarshal([]byte(`{"key":7}`), &body); err == nil {
		t.Error("a number should be refused")
	}
}

func TestMaskSecretIsTheConstant(t *testing.T) {
	if got := maskSecret(""); got != "" {
		t.Errorf("an empty secret must stay empty, got %q", got)
	}
	for _, value := range []string{"ab", "42abcdefghijklmnopqrstuvwxyzd5"} {
		if got := maskSecret(value); got != secretMask {
			t.Errorf("maskSecret(%q) = %q, want %q", value, got, secretMask)
		}
	}
	masked := maskSecret("original")
	if resolveSecretField(true, &masked, "original") != "original" {
		t.Errorf("the read mask must round-trip as keep, got %q", masked)
	}
}
