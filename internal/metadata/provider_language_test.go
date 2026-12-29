// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Each provider wants its own spelling of the library language, and a wrong one queries the wrong language or fails outright

package metadata

import "testing"

func TestNormalizeTMDBLanguage(t *testing.T) {
	cases := map[string]string{
		"de-DE": "de-DE", "de": "de", "ger": "de", "deu": "de",
		"pt-PT": "pt-PT", "pt-BR": "pt-BR",
		"ja": "ja", "zh-CN": "zh-CN",
		"": "",
	}
	for in, want := range cases {
		if got := normalizeTMDBLanguage(in); got != want {
			t.Errorf("normalizeTMDBLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

// TheTVDB takes ISO 639-2/T, so every library language must reach it as three letters and not the first three characters
func TestNormalizeTVDBLanguage(t *testing.T) {
	cases := map[string]string{
		"de-DE": "deu", "de": "deu", "ger": "deu", "deu": "deu",
		"en-US": "eng", "en-GB": "eng",
		"fr-FR": "fra", "fre": "fra",
		"pt-PT": "por", "pt-BR": "por",
		"ja": "jpn", "ko": "kor", "nl": "nld", "zh-CN": "zho",
		"": "",
	}
	for in, want := range cases {
		if got := normalizeTVDBLanguage(in); got != want {
			t.Errorf("normalizeTVDBLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}
