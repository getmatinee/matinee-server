// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Spelling rules every genre and keyword passes before interning, so the tables hold one row per name and not per spelling

package metadata

import (
	"html"
	"strings"
	"unicode"
)

// What a truncated entity or a trailing separator leaves at the edges of a name
const vocabularyEdgeCutset = " &,;/|_-."

// ID3 genre frames and single-string payloads such as TheAudioDB's join names with a comma or a semicolon
func SplitVocabularyNames(value string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == ',' }) {
		if name := NormalizeVocabularyName(part); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// NFO files and most providers deliver a genre list whose entries may each carry several names
func SplitVocabularyList(values []string) []string {
	var out []string
	for _, value := range values {
		out = append(out, SplitVocabularyNames(value)...)
	}
	return out
}

// Empty when nothing letter-like remains, and only all-lowercase names are title cased so EDM or R&B keep their shape
func NormalizeVocabularyName(value string) string {
	name := strings.Join(strings.Fields(html.UnescapeString(value)), " ")
	name = strings.Trim(name, vocabularyEdgeCutset)
	if !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	if name == strings.ToLower(name) {
		name = titleCaseName(name)
	}
	return name
}

func titleCaseName(name string) string {
	runes := []rune(name)
	start := true
	for i, r := range runes {
		switch {
		case r == ' ' || r == '-' || r == '/':
			start = true
		case start:
			runes[i] = unicode.ToUpper(r)
			start = false
		}
	}
	return string(runes)
}
