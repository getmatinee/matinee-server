// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the album.nfo sidecar round trip, its discovery and the disc-subfolder-aware album directory

package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlbumNFORoundtrip(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "album.nfo")
	release := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	details := &AlbumDetails{
		Title:       "Ladylike",
		Artist:      "Monrose",
		Overview:    "Third studio album.",
		ReleaseDate: &release,
		Genres:      []string{"Pop", "Dance"},
	}
	tracks := []AlbumTrack{
		{Disc: 1, Position: 1, Title: "Like A Lady", DurationSeconds: 199},
		{Disc: 1, Position: 2, Title: "Certified", DurationSeconds: 185},
	}
	added := time.Date(2023, 10, 25, 22, 10, 13, 0, time.UTC)
	meta := NFOMeta{DateAdded: added, Locked: true}
	if err := writeAlbumNFO(nfoPath, details, StoredAlbumIDs{"musicbrainz": "mb-123", "audiodb": "adb-456", "discogs": "dg-789"}, ArtworkPaths{PosterPath: filepath.Join(dir, "cover.jpg")}, tracks, meta); err != nil {
		t.Fatalf("writeAlbumNFO: %v", err)
	}

	raw, err := os.ReadFile(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<lockdata>true</lockdata>",
		"<albumartist>Monrose</albumartist>",
		"<releasedate>2010-01-01</releasedate>",
		"<dateadded>2023-10-25 22:10:13</dateadded>",
		"<runtime>6</runtime>",
		"<duration>3:19</duration>",
		"<position>2</position>",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("album.nfo missing %s", want)
		}
	}

	if got := FindAlbumNFO(dir); got != nfoPath {
		t.Fatalf("FindAlbumNFO = %q, want %q", got, nfoPath)
	}

	data, err := ParseAlbumNFO(nfoPath)
	if err != nil {
		t.Fatalf("ParseAlbumNFO: %v", err)
	}
	if data.Details.Title != "Ladylike" || data.Details.Artist != "Monrose" {
		t.Errorf("title/artist = %q/%q", data.Details.Title, data.Details.Artist)
	}
	if data.Details.Overview != "Third studio album." {
		t.Errorf("overview = %q", data.Details.Overview)
	}
	if data.Details.ReleaseDate == nil || data.Details.ReleaseDate.Year() != 2010 {
		t.Errorf("release date = %v, want year 2010", data.Details.ReleaseDate)
	}
	if len(data.Details.Genres) != 2 || data.Details.Genres[0] != "Pop" {
		t.Errorf("genres = %v", data.Details.Genres)
	}
	if data.IDs["musicbrainz"] != "mb-123" || data.IDs["audiodb"] != "adb-456" || data.IDs["discogs"] != "dg-789" {
		t.Errorf("provider ids = %v", data.IDs)
	}

	// Rewrites after the album lost two ids must not carry them over from the old file
	if err := writeAlbumNFO(nfoPath, details, StoredAlbumIDs{"discogs": "dg-789"}, ArtworkPaths{}, tracks, meta); err != nil {
		t.Fatalf("writeAlbumNFO again: %v", err)
	}
	data, err = ParseAlbumNFO(nfoPath)
	if err != nil {
		t.Fatalf("ParseAlbumNFO again: %v", err)
	}
	if len(data.IDs) != 1 || data.IDs["discogs"] != "dg-789" {
		t.Errorf("provider ids after the rewrite = %v, want only the Discogs id", data.IDs)
	}
	if data.Details.Overview != "Third studio album." {
		t.Errorf("the rewrite lost the review: %q", data.Details.Overview)
	}
}

func TestFindAlbumNFOMissing(t *testing.T) {
	if got := FindAlbumNFO(t.TempDir()); got != "" {
		t.Errorf("FindAlbumNFO on empty dir = %q, want empty", got)
	}
}

func TestParseAlbumNFOForeign(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "album.nfo")
	raw := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<album>
  <title>Balance</title>
  <musicbrainzreleasegroupid>abcd-ef</musicbrainzreleasegroupid>
  <artist>Armin van Buuren</artist>
  <genre>Trance</genre>
  <year>2019</year>
  <review>Seventh studio album.</review>
</album>`
	if err := os.WriteFile(nfoPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := ParseAlbumNFO(nfoPath)
	if err != nil {
		t.Fatalf("ParseAlbumNFO: %v", err)
	}
	if data.Details.Title != "Balance" || data.Details.Artist != "Armin van Buuren" {
		t.Errorf("title/artist = %q/%q", data.Details.Title, data.Details.Artist)
	}
	if data.IDs["musicbrainz"] != "abcd-ef" {
		t.Errorf("musicbrainz id = %q", data.IDs["musicbrainz"])
	}
}

func TestAlbumDirForTrack(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/m/Album/track.flac", "/m/Album"},
		{"/m/Album/CD1/track.flac", "/m/Album"},
		{"/m/Album/Digital Media 01/track.flac", "/m/Album"},
		{"/m/Album/Disc 2/track.flac", "/m/Album"},
		{"/m/Album/Bonus/track.flac", "/m/Album/Bonus"},
	}
	for _, c := range cases {
		if got := AlbumDirForTrack(c.path); got != c.want {
			t.Errorf("AlbumDirForTrack(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}
