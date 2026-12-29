// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the settings readers, above all that an unwritten flag is the caller's default and not false

package settingsval

import "testing"

func TestBoolDefaultTreatsNilAsTheDefault(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name string
		v    *bool
		def  bool
		want bool
	}{
		{"nil takes a true default", nil, true, true},
		{"nil takes a false default", nil, false, false},
		{"a stored false beats a true default", &no, true, false},
		{"a stored true beats a false default", &yes, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BoolDefault(tc.v, tc.def); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestJSONMapAlwaysHandsBackAMap(t *testing.T) {
	cases := []struct {
		name string
		data string
		want int
	}{
		{"an absent blob", "", 0},
		{"an unreadable blob", "{not json", 0},
		{"a stored object", `{"mode":"reset","reidentify":true}`, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := JSONMap([]byte(tc.data))
			if got == nil {
				t.Fatal("a nil map came back")
			}
			if len(got) != tc.want {
				t.Errorf("got %d keys, want %d", len(got), tc.want)
			}
		})
	}
}
