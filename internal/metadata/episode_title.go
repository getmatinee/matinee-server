// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Cleans filename-derived episode titles

package metadata

import (
	"regexp"
	"strings"
	"time"
)

var (
	SeasonEpisodePattern    = regexp.MustCompile(`(?i)s(\d{1,4})[\s\-._]?e(\d{1,4})`)
	AltSeasonEpisodePattern = regexp.MustCompile(`(?i)(?:^|[^0-9])(\d{1,2})x(\d{1,3})(?:[^0-9]|$)`)
)

var airDatePattern = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d{2})[\s._-](0[1-9]|1[0-2])[\s._-](0[1-9]|[12]\d|3[01])(?:[^0-9]|$)`)

// The day in the filename of a daily show, which takes the place of season and episode there
func FilenameAirDate(name string) (time.Time, bool) {
	matches := airDatePattern.FindStringSubmatch(name)
	if matches == nil || SeasonEpisodePattern.MatchString(name) || AltSeasonEpisodePattern.MatchString(name) {
		return time.Time{}, false
	}
	day, err := time.Parse("2006-01-02", strings.Join(matches[1:], "-"))
	return day, err == nil
}

var (
	separatorRuns      = regexp.MustCompile(`[\s\-_.:;,!?']+`)
	edgeSeparators     = regexp.MustCompile(`^[\s\-._:]+|[\s\-._:]+$`)
	innerSeparatorRuns = regexp.MustCompile(`\s*-(?:[\s\-._]*-)+\s*`)
)

const titleSeparatorBytes = " \t-_.:;,!?'"

func SanitizeEpisodeTitle(seriesTitle, raw string) string {
	title := strings.TrimSpace(raw)
	if title == "" {
		return ""
	}
	if !strings.Contains(title, " ") && strings.ContainsAny(title, "._") {
		title = strings.NewReplacer(".", " ", "_", " ").Replace(title)
	}
	if prefix := matchTitlePrefix(seriesTitle, title); prefix > 0 {
		title = title[prefix:]
	}
	title = SeasonEpisodePattern.ReplaceAllString(title, " ")
	title = AltSeasonEpisodePattern.ReplaceAllString(title, " ")
	title = airDatePattern.ReplaceAllString(title, " ")
	title = innerSeparatorRuns.ReplaceAllString(title, " - ")
	title = edgeSeparators.ReplaceAllString(title, "")
	return stripReleaseInfo(strings.Join(strings.Fields(title), " "))
}

// Release names put two or more tags after the episode name, so the first of them ends it, and one tag alone may be part of a real title
func stripReleaseInfo(title string) string {
	tokens := tokenizeReleaseName(title)
	lead := 0
	for lead < len(tokens) && isWeakReleaseTag(tokens[lead]) {
		lead++
	}
	if lead < len(tokens) && isStrongTagAt(tokens, lead) {
		return ""
	}
	for i := lead + 1; i < len(tokens); i++ {
		if !isStrongTagAt(tokens, i) {
			continue
		}
		strong := 0
		for j := i; j < len(tokens); j++ {
			if isStrongTagAt(tokens, j) {
				strong++
			}
		}
		if strong < 2 {
			return title
		}
		kept := tokens[:i]
		for len(kept) > 1 && isWeakReleaseTag(kept[len(kept)-1]) {
			kept = kept[:len(kept)-1]
		}
		return edgeSeparators.ReplaceAllString(strings.Join(kept, " "), "")
	}
	return title
}

func isWeakReleaseTag(token string) bool {
	_, weak := weakReleaseTags[strings.ToLower(token)]
	return weak
}

func matchTitlePrefix(seriesTitle, raw string) int {
	pattern := normalizeTitleTokens(seriesTitle)
	if pattern == "" {
		return 0
	}
	lower := strings.ToLower(raw)
	pos := 0
	for token := range strings.FieldsSeq(pattern) {
		for pos < len(lower) && isTitleSeparator(lower[pos]) {
			pos++
		}
		if !strings.HasPrefix(lower[pos:], token) {
			return 0
		}
		pos += len(token)
	}
	if pos < len(lower) && !isTitleSeparator(lower[pos]) {
		return 0
	}
	if pos > len(raw) {
		return 0
	}
	return pos
}

func isTitleSeparator(b byte) bool {
	return strings.IndexByte(titleSeparatorBytes, b) >= 0
}

func normalizeTitleTokens(title string) string {
	lowered := strings.ToLower(strings.TrimSpace(title))
	return strings.TrimSpace(separatorRuns.ReplaceAllString(lowered, " "))
}
