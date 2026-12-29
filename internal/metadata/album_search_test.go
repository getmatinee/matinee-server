// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the album search helpers, from folder-name parsing and the artist splitter to the MusicBrainz query and album scoring

package metadata

import (
	"testing"
	"time"
)

func TestParseAlbumFolderName(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		input string
		album string
		year  *int
	}{
		{"1977 (2023)", "1977", intPtr(2023)},
		{"The Wall (1979)", "The Wall", intPtr(1979)},
		{"1977", "1977", nil},
		{"(2023)", "(2023)", nil},
		{"Album Name", "Album Name", nil},
		{"Album (Live)", "Album (Live)", nil},
		{"Album (1899)", "Album (1899)", nil},
		{"  Spaced (2001)  ", "Spaced", intPtr(2001)},
	}
	for _, tt := range tests {
		album, year := ParseAlbumFolderName(tt.input)
		if album != tt.album {
			t.Errorf("ParseAlbumFolderName(%q) album = %q, want %q", tt.input, album, tt.album)
		}
		if (year == nil) != (tt.year == nil) || (year != nil && *year != *tt.year) {
			t.Errorf("ParseAlbumFolderName(%q) year = %v, want %v", tt.input, year, tt.year)
		}
	}
}

func TestSplitArtistAlbum(t *testing.T) {
	tests := []struct {
		input  string
		artist string
		album  string
	}{
		{"Sirenia - 1977", "Sirenia", "1977"},
		{"1977", "", "1977"},
		{"Artist: Album", "Artist", "Album"},
		{"Plain Album Name", "", "Plain Album Name"},
	}
	for _, tt := range tests {
		artist, album := SplitArtistAlbum(tt.input)
		if artist != tt.artist || album != tt.album {
			t.Errorf("SplitArtistAlbum(%q) = (%q, %q), want (%q, %q)", tt.input, artist, album, tt.artist, tt.album)
		}
	}
}

func TestMusicBrainzAlbumQuery(t *testing.T) {
	tests := []struct {
		artist string
		album  string
		want   string
	}{
		{"Sirenia", "1977", `releasegroup:"1977" AND artist:"Sirenia"`},
		{"", "1977", `releasegroup:"1977"`},
		{"Sirenia", "", `artist:"Sirenia"`},
		{"", "", ""},
		{`A "Quoted" Band`, "Album", `releasegroup:"Album" AND artist:"A \"Quoted\" Band"`},
	}
	for _, tt := range tests {
		if got := musicBrainzAlbumQuery(tt.artist, tt.album); got != tt.want {
			t.Errorf("musicBrainzAlbumQuery(%q, %q) = %q, want %q", tt.artist, tt.album, got, tt.want)
		}
	}
}

func TestPickBestAlbum(t *testing.T) {
	date := func(year int) *time.Time {
		d := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		return &d
	}
	intPtr := func(v int) *int { return &v }

	results := []SearchResult{
		{ID: "wrong-artist", Title: "1977", Artist: "Ash", ReleaseDate: date(1996)},
		{ID: "sirenia", Title: "1977", Artist: "Sirenia", ReleaseDate: date(2023)},
		{ID: "unrelated", Title: "Nineteen Seventy Seven", Artist: "Sirenia", ReleaseDate: date(2023)},
	}

	best, ok := pickBestAlbum(results, AlbumQuery{Artist: "Sirenia", Album: "1977", Year: intPtr(2023)}, "normal")
	if !ok || best.ID != "sirenia" {
		t.Errorf("artist+year pick = (%q, %v), want (sirenia, true)", best.ID, ok)
	}

	best, ok = pickBestAlbum(results, AlbumQuery{Album: "1977", Year: intPtr(1996)}, "normal")
	if !ok || best.ID != "wrong-artist" {
		t.Errorf("year-only pick = (%q, %v), want (wrong-artist, true)", best.ID, ok)
	}

	if _, ok := pickBestAlbum(nil, AlbumQuery{Album: "1977"}, "normal"); ok {
		t.Error("empty results must not match")
	}

	junk := []SearchResult{{ID: "junk", Title: "Completely Different", Artist: "Nobody"}}
	if _, ok := pickBestAlbum(junk, AlbumQuery{Album: "1977"}, "normal"); ok {
		t.Error("zero title overlap must be rejected under normal strictness")
	}
}
