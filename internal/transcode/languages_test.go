// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for language labels and code folding

package transcode

import "testing"

// Tracks are named in the language itself, so a viewer looking for German finds "Deutsch" in any interface language
func TestLanguageName(t *testing.T) {
	cases := []struct {
		code string
		want string
	}{
		{"eng", "English"},
		{"en", "English"},
		{"ger", "Deutsch"},
		{"deu", "Deutsch"},
		{" DE ", "Deutsch"},
		{"fre", "français"},
		{"fra", "français"},
		{"cze", "čeština"},
		{"jpn", "日本語"},
		{"hrv", "hrvatski"},
		{"vie", "Tiếng Việt"},
		{"fil", "Filipino"},
		{"", ""},
		{"und", ""},
		{"zzz", "ZZZ"},
	}
	for _, c := range cases {
		if got := languageName(c.code); got != c.want {
			t.Errorf("languageName(%q) = %q, want %q", c.code, got, c.want)
		}
	}
}
