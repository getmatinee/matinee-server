// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Language-code canonicalization and display names for audio and subtitle track selection

package transcode

import (
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// mkv writes the ISO 639-2 bibliographic set the rest of the system stores, so x/text's 639-1 base maps back to it
var bibliographicCodes = map[string]string{
	"sq": "alb", "hy": "arm", "eu": "baq", "my": "bur", "zh": "chi",
	"cs": "cze", "nl": "dut", "fr": "fre", "ka": "geo", "de": "ger",
	"el": "gre", "is": "ice", "mk": "mac", "mi": "mao", "ms": "may",
	"fa": "per", "ro": "rum", "sk": "slo", "bo": "tib", "cy": "wel",
}

func parseLang(code string) (language.Tag, bool) {
	code = strings.TrimSpace(code)
	if code == "" || strings.EqualFold(code, "und") {
		return language.Und, false
	}
	tag, err := language.All.Parse(code)
	if err != nil || tag == language.Und {
		return language.Und, false
	}
	return tag, true
}

// The language's own name, which viewers recognize whatever the interface language. Falls back to the upper-cased code
func languageName(code string) string {
	tag, ok := parseLang(code)
	if !ok {
		if strings.EqualFold(strings.TrimSpace(code), "und") {
			return ""
		}
		return strings.ToUpper(strings.TrimSpace(code))
	}
	if name := display.Self.Name(tag); name != "" {
		return name
	}
	return strings.ToUpper(strings.TrimSpace(code))
}

// Matches whichever ISO 639 spelling either side used. Undetermined tags match nothing, themselves included
func SameLanguage(a, b string) bool {
	left := NormalizeLang(a)
	return left != "" && left == NormalizeLang(b)
}

func NormalizeLang(code string) string {
	tag, ok := parseLang(code)
	if !ok {
		if strings.EqualFold(strings.TrimSpace(code), "und") {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(code))
	}
	base, confidence := tag.Base()
	if confidence == language.No {
		return strings.ToLower(strings.TrimSpace(code))
	}
	if bib, ok := bibliographicCodes[base.String()]; ok {
		return bib
	}
	return strings.ToLower(base.ISO3())
}
