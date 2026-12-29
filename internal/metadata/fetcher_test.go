// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for release-name parsing and the search-title helpers

package metadata

import (
	"strings"
	"testing"
	"time"
)

func TestParseReleaseName(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	tests := []struct {
		name  string
		input string
		title string
		year  *int
	}{
		{
			name:  "year based season marker cuts the title",
			input: "Xenius.S2014E180.1080p.WEB-DL",
			title: "Xenius",
			year:  nil,
		},
		{
			name:  "scene name with year, source, codec and group",
			input: "The.Matrix.1999.1080p.BluRay.x264-GRP",
			title: "The Matrix",
			year:  intPtr(1999),
		},
		{
			name:  "german dual language marker is release info",
			input: "Der.Film.2019.German.DL.1080p.BluRay.x264-GRP",
			title: "Der Film",
			year:  intPtr(2019),
		},
		{
			name:  "trailing german dual language marker without a year",
			input: "Der Film German DL",
			title: "Der Film",
			year:  nil,
		},
		{
			name:  "plain title with parenthesized year",
			input: "Movie Name (2019)",
			title: "Movie Name",
			year:  intPtr(2019),
		},
		{
			name:  "episode style name is cut at the SxxEyy marker",
			input: "Show.Name.S01E02.720p.WEB-DL",
			title: "Show Name",
			year:  nil,
		},
		{
			name:  "dotted acronym title is preserved",
			input: "S.W.A.T",
			title: "S.W.A.T",
			year:  nil,
		},
		{
			name:  "dotted acronym with year and tags",
			input: "S.W.A.T.2017.1080p.WEB.h264-GROUP",
			title: "S.W.A.T",
			year:  intPtr(2017),
		},
		{
			name:  "bracketed release group prefix",
			input: "[GRP] Movie.Name.2020.WEBRip.x264",
			title: "Movie Name",
			year:  intPtr(2020),
		},
		{
			name:  "parenthesized release tag",
			input: "Movie Name (WEBRip)",
			title: "Movie Name",
			year:  nil,
		},
		{
			name:  "language tag without preceding year",
			input: "Der.Untergang.German.1080p.BluRay.x264",
			title: "Der Untergang",
			year:  nil,
		},
		{
			name:  "language word inside a real title is kept",
			input: "The English Patient",
			title: "The English Patient",
			year:  nil,
		},
		{
			name:  "last year candidate wins over a year-like title word",
			input: "Blade.Runner.2049.2017.2160p.WEB-DL.x265",
			title: "Blade Runner 2049",
			year:  intPtr(2017),
		},
		{
			name:  "leading year-like word is part of the title",
			input: "1917.2019.1080p.BluRay",
			title: "1917",
			year:  intPtr(2019),
		},
		{
			name:  "year-only title with parenthesized year",
			input: "2012 (2009)",
			title: "2012",
			year:  intPtr(2009),
		},
		{
			name:  "plain title untouched",
			input: "Movie Name",
			title: "Movie Name",
			year:  nil,
		},
		{
			// Scene names carry the real year after the title, as in "Wonder.Woman.1984.2020....", which parses correctly
			name:  "bare trailing year is treated as release year",
			input: "Wonder Woman 1984",
			title: "Wonder Woman",
			year:  intPtr(1984),
		},
		{
			name:  "single dot in a spaced title is preserved",
			input: "Mr. Robot",
			title: "Mr. Robot",
			year:  nil,
		},
		{
			name:  "weak tags after the year are dropped",
			input: "Movie.Name.2019.German.DTS.DL.1080p.BluRay.x264-XYZ",
			title: "Movie Name",
			year:  intPtr(2019),
		},
		{
			name:  "weak tag between year and resolution",
			input: "Titanic 1997 REMASTERED 1080p",
			title: "Titanic",
			year:  intPtr(1997),
		},
		{
			name:  "year followed by regular words stays in the title",
			input: "Road to 2020 Documentary",
			title: "Road to 2020 Documentary",
			year:  nil,
		},
		{
			name:  "audio channel layout in dotted name",
			input: "Movie.Name.DD5.1.x264",
			title: "Movie Name",
			year:  nil,
		},
		{
			name:  "underscore separators",
			input: "Movie_Name_2021_720p",
			title: "Movie Name",
			year:  intPtr(2021),
		},
		{
			name:  "trailing part marker is dropped with the year kept",
			input: "Movie Name (2008) - part01",
			title: "Movie Name",
			year:  intPtr(2008),
		},
		{
			name:  "scene name ending in a cd marker",
			input: "movie.name.2008.dvdrip.xvid-grp.cd2",
			title: "movie name",
			year:  intPtr(2008),
		},
		{
			name:  "a spaced part word belongs to the title",
			input: "Harry Potter and the Deathly Hallows Part 1 (2010)",
			title: "Harry Potter and the Deathly Hallows Part 1",
			year:  intPtr(2010),
		},
		{
			name:  "empty input",
			input: "",
			title: "",
			year:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			title, year := ParseReleaseName(tc.input)
			if title != tc.title {
				t.Errorf("ParseReleaseName(%q) title = %q, want %q", tc.input, title, tc.title)
			}
			switch {
			case tc.year == nil && year != nil:
				t.Errorf("ParseReleaseName(%q) year = %d, want nil", tc.input, *year)
			case tc.year != nil && year == nil:
				t.Errorf("ParseReleaseName(%q) year = nil, want %d", tc.input, *tc.year)
			case tc.year != nil && year != nil && *tc.year != *year:
				t.Errorf("ParseReleaseName(%q) year = %d, want %d", tc.input, *year, *tc.year)
			}
		})
	}
}

func TestSplitPartSuffix(t *testing.T) {
	cases := []struct {
		stem   string
		base   string
		number int
		ok     bool
	}{
		{"Movie - part1", "Movie", 1, true},
		{"Movie (2008) - part01", "Movie (2008)", 1, true},
		{"Movie.pt2", "Movie", 2, true},
		{"Movie_cd1", "Movie", 1, true},
		{"Movie - disc2", "Movie", 2, true},
		{"Movie - Disk 03", "Movie", 3, true},
		{"Movie.DVD.2", "Movie", 2, true},
		{"Movie (part 2)", "Movie", 2, true},
		{"Movie [CD1]", "Movie", 1, true},
		{"Movie - Part 1", "", 0, false},
		{"Harry Potter and the Deathly Hallows Part 1", "", 0, false},
		{"Kill Bill Vol. 1", "", 0, false},
		{"Movie.Part.1", "", 0, false},
		{"Movie - part100", "", 0, false},
		{"Movie - part0", "", 0, false},
		{"part1", "", 0, false},
		{"Movie", "", 0, false},
		{"Departure", "", 0, false},
		{"Movie - 2", "", 0, false},
	}
	for _, c := range cases {
		base, number, ok := SplitPartSuffix(c.stem)
		if base != c.base || number != c.number || ok != c.ok {
			t.Errorf("SplitPartSuffix(%q) = (%q, %d, %v), want (%q, %d, %v)",
				c.stem, base, number, ok, c.base, c.number, c.ok)
		}
	}
}

// Every part-marker pattern is built from the shared vocabulary, so each word must behave as its group promises in all three
func TestPartMarkerVocabulary(t *testing.T) {
	for word := range strings.SplitSeq(discPartWords, "|") {
		if base, number, ok := SplitPartSuffix("Movie - " + word + " 2"); !ok || base != "Movie" || number != 2 {
			t.Errorf("a disc word may carry any separator: %q gave (%q, %d, %v)", word, base, number, ok)
		}
		if base, _, ok := SplitPartSuffix("Movie [" + word + "1]"); !ok || base != "Movie" {
			t.Errorf("bracketed %q was not recognized", word)
		}
		if got := StripPartMarkers("Movie " + word + "2 (2008)"); got != "Movie (2008)" {
			t.Errorf("StripPartMarkers left %q behind: %q", word, got)
		}
	}
	for word := range strings.SplitSeq(titlePartWords, "|") {
		if _, _, ok := SplitPartSuffix("Movie - " + word + " 2"); ok {
			t.Errorf("a spaced %q belongs to the title and must not split", word)
		}
		if base, number, ok := SplitPartSuffix("Movie - " + word + "2"); !ok || base != "Movie" || number != 2 {
			t.Errorf("joined %q was not recognized: (%q, %d, %v)", word, base, number, ok)
		}
		if base, _, ok := SplitPartSuffix("Movie (" + word + " 2)"); !ok || base != "Movie" {
			t.Errorf("inside brackets the spelling of %q is free", word)
		}
		if got := StripPartMarkers("Movie " + word + "2 (2008)"); got != "Movie (2008)" {
			t.Errorf("StripPartMarkers left %q behind: %q", word, got)
		}
	}
}

func TestStripPartMarkers(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Movie - part01 (2008)", "Movie (2008)"},
		{"Movie [CD2]", "Movie"},
		{"Movie", "Movie"},
		{"Harry Potter and the Deathly Hallows Part 1", "Harry Potter and the Deathly Hallows Part 1"},
		{"Kill Bill Vol. 1", "Kill Bill Vol. 1"},
	}
	for _, c := range cases {
		if got := StripPartMarkers(c.title); got != c.want {
			t.Errorf("StripPartMarkers(%q) = %q, want %q", c.title, got, c.want)
		}
	}
}

func TestExtractYearFromTitle(t *testing.T) {
	tests := []struct {
		input string
		want  *int
	}{
		{"Movie Name (2019)", func() *int { y := 2019; return &y }()},
		{"The.Matrix.1999.1080p", func() *int { y := 1999; return &y }()},
		{"Movie Name", nil},
		// Leading year-like words are never the release year
		{"2012", nil},
	}
	for _, tc := range tests {
		got := ExtractYearFromTitle(tc.input)
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("ExtractYearFromTitle(%q) = %d, want nil", tc.input, *got)
		case tc.want != nil && got == nil:
			t.Errorf("ExtractYearFromTitle(%q) = nil, want %d", tc.input, *tc.want)
		case tc.want != nil && got != nil && *tc.want != *got:
			t.Errorf("ExtractYearFromTitle(%q) = %d, want %d", tc.input, *got, *tc.want)
		}
	}
}

func TestPickBest(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	date := func(year int) *time.Time {
		d := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		return &d
	}

	tests := []struct {
		name       string
		results    []SearchResult
		title      string
		year       *int
		strictness string
		wantID     string
		wantOK     bool
	}{
		{
			name: "exact title wins over provider order",
			results: []SearchResult{
				{ID: "a", Title: "The Matrix Reloaded"},
				{ID: "b", Title: "The Matrix"},
			},
			title:  "The Matrix",
			wantID: "b",
			wantOK: true,
		},
		{
			name: "exact year breaks a title tie",
			results: []SearchResult{
				{ID: "a", Title: "Dune", ReleaseDate: date(1984)},
				{ID: "b", Title: "Dune", ReleaseDate: date(2021)},
			},
			title:  "Dune",
			year:   intPtr(2021),
			wantID: "b",
			wantOK: true,
		},
		{
			name: "prefix match without year is accepted",
			results: []SearchResult{
				{ID: "a", Title: "The Matrix Reloaded"},
			},
			title:  "The Matrix",
			wantID: "a",
			wantOK: true,
		},
		{
			name: "zero title overlap is rejected",
			results: []SearchResult{
				{ID: "a", Title: "Something Else Entirely", ReleaseDate: date(2019)},
			},
			title:  "My Home Video",
			year:   intPtr(2019),
			wantOK: false,
		},
		{
			name: "substring-only match with contradicting year is rejected",
			results: []SearchResult{
				{ID: "a", Title: "The Great Matrix of Life", ReleaseDate: date(1975)},
			},
			title:  "Matrix of Life",
			year:   intPtr(2020),
			wantOK: false,
		},
		{
			name: "substring-only match without year info is accepted",
			results: []SearchResult{
				{ID: "a", Title: "The Great Matrix of Life"},
			},
			title:  "Matrix of Life",
			year:   intPtr(2020),
			wantID: "a",
			wantOK: true,
		},
		{
			name: "exact title with contradicting year requires review",
			results: []SearchResult{
				{ID: "a", Title: "Nosferatu", ReleaseDate: date(1922)},
			},
			title:  "Nosferatu",
			year:   intPtr(2024),
			wantOK: false,
		},
		{
			name: "empty normalized title requires review",
			results: []SearchResult{
				{ID: "a", Title: "Whatever"},
				{ID: "b", Title: "Other"},
			},
			title:  "!!!",
			wantOK: false,
		},
		{
			name: "lenient accepts a substring match with contradicting year",
			results: []SearchResult{
				{ID: "a", Title: "The Great Matrix of Life", ReleaseDate: date(1975)},
			},
			title:      "Matrix of Life",
			year:       intPtr(2020),
			strictness: "lenient",
			wantID:     "a",
			wantOK:     true,
		},
		{
			name: "lenient still rejects zero title overlap",
			results: []SearchResult{
				{ID: "a", Title: "Something Else Entirely"},
			},
			title:      "My Home Video",
			strictness: "lenient",
			wantOK:     false,
		},
		{
			name: "strict rejects a substring-only match",
			results: []SearchResult{
				{ID: "a", Title: "The Great Matrix of Life", ReleaseDate: date(2020)},
			},
			title:      "Matrix of Life",
			year:       intPtr(2020),
			strictness: "strict",
			wantOK:     false,
		},
		{
			name: "strict rejects a prefix match with contradicting year",
			results: []SearchResult{
				{ID: "a", Title: "The Matrix Reloaded", ReleaseDate: date(2003)},
			},
			title:      "The Matrix",
			year:       intPtr(2020),
			strictness: "strict",
			wantOK:     false,
		},
		{
			name: "strict accepts a prefix match with matching year",
			results: []SearchResult{
				{ID: "a", Title: "The Matrix Reloaded", ReleaseDate: date(2003)},
			},
			title:      "The Matrix",
			year:       intPtr(2003),
			strictness: "strict",
			wantID:     "a",
			wantOK:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			best, ok := pickBest(tc.results, tc.title, tc.year, tc.strictness)
			if ok != tc.wantOK {
				t.Fatalf("pickBest(%q) ok = %v, want %v", tc.title, ok, tc.wantOK)
			}
			if tc.wantOK && best.ID != tc.wantID {
				t.Errorf("pickBest(%q) = %q, want %q", tc.title, best.ID, tc.wantID)
			}
		})
	}
}

func TestSimplifySearchTitle(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"The Lord of the Rings: The Fellowship of the Ring", "The Lord of the Rings"},
		{"Birdman - The Unexpected Virtue of Ignorance", "Birdman"},
		{"Plain Title", "Plain Title"},
	}
	for _, tc := range tests {
		if got := simplifySearchTitle(tc.input); got != tc.want {
			t.Errorf("simplifySearchTitle(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestPickBestYearContradictionRejectsPartialTitles(t *testing.T) {
	year := 1979
	aliens := time.Date(1986, 7, 18, 0, 0, 0, 0, time.UTC)
	alien := time.Date(1979, 5, 25, 0, 0, 0, 0, time.UTC)
	prefixOnly := []SearchResult{{ID: "aliens", Title: "Aliens", ReleaseDate: &aliens}}
	exactOnly := []SearchResult{{ID: "alien", Title: "Alien", ReleaseDate: &alien}}
	both := append(prefixOnly, exactOnly...)

	tests := []struct {
		name       string
		results    []SearchResult
		strictness string
		wantID     string
		wantOK     bool
	}{
		{"normal rejects a prefix match seven years off", prefixOnly, "normal", "", false},
		{"strict rejects a prefix match seven years off", prefixOnly, "strict", "", false},
		{"lenient still accepts a prefix match seven years off", prefixOnly, "lenient", "aliens", true},
		{"normal accepts an exact title with the year", exactOnly, "normal", "alien", true},
		{"the exact title wins when both are present", both, "normal", "alien", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			best, ok := pickBest(tc.results, "Alien", &year, tc.strictness)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if tc.wantOK && best.ID != tc.wantID {
				t.Errorf("best = %q, want %q", best.ID, tc.wantID)
			}
		})
	}
}

func TestRemakesNeedReviewAndTiesFollowTheProviderOrder(t *testing.T) {
	year := 2021
	old := time.Date(1984, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"normal", "strict"} {
		results := []SearchResult{{ID: "1", Title: "Dune", ReleaseDate: &old}}
		if _, ok := pickBest(results, "Dune", &year, mode); ok {
			t.Errorf("%s accepted wrong remake", mode)
		}
		results = append(results, SearchResult{ID: "2", Title: "Dune", ReleaseDate: &newer})
		if got, ok := pickBest(results, "Dune", &year, mode); !ok || got.ID != "2" {
			t.Errorf("%s should allow adjacent release year", mode)
		}
		got, ok := pickBest(results, "Dune", nil, mode)
		if mode == "strict" && ok {
			t.Errorf("strict guessed between two equal candidates")
		}
		if mode == "normal" && (!ok || got.ID != "1") {
			t.Errorf("normal took %q, %t for a tie, want the first result of the provider", got.ID, ok)
		}
	}
	if ids := SourceIDs("movies/Film [tmdbid-42]/Film (2021) {imdb-tt1234567}.mkv", false); ids.TMDB != "42" || ids.IMDB != "tt1234567" {
		t.Fatalf("source IDs %+v", ids)
	}
}

func TestBlankProviderTitlesCannotMatchByYear(t *testing.T) {
	year := 2021
	release := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"lenient", "normal", "strict"} {
		if _, ok := pickBest([]SearchResult{{ID: "42", Title: "...", ReleaseDate: &release}}, "Heat", &year, mode); ok {
			t.Errorf("%s accepted an empty title", mode)
		}
	}
}
