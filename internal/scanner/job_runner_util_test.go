// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the shared scanner helpers, above all the year a search query may take from a path

package scanner

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestYearFromBasename(t *testing.T) {
	cases := []struct {
		name string
		path string
		want int
	}{
		{
			name: "year in the file name",
			path: "/media/movies/Blade Runner (1982).mkv",
			want: 1982,
		},
		{
			name: "year in the show folder",
			path: "/media/tv/Show Name (2005)",
			want: 2005,
		},
		{
			name: "a media root carrying a year says nothing about the item",
			path: "/media/movies 2024/Some Movie.mkv",
			want: 0,
		},
		{
			name: "a parent folder carrying a year says nothing either",
			path: "/media/tv/Best of 2019/Show Name/S01E01.mkv",
			want: 0,
		},
		{
			name: "scene name",
			path: "/media/movies/The.Matrix.1999.1080p.BluRay.x264-GRP.mkv",
			want: 1999,
		},
		{
			name: "dotted show folder",
			path: "/media/tv/S.W.A.T.2017",
			want: 2017,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := yearFromBasename(tc.path)
			switch {
			case got == nil && tc.want != 0:
				t.Errorf("yearFromBasename(%q) = nil, want %d", tc.path, tc.want)
			case got != nil && tc.want == 0:
				t.Errorf("yearFromBasename(%q) = %d, want nil", tc.path, *got)
			case got != nil && *got != tc.want:
				t.Errorf("yearFromBasename(%q) = %d, want %d", tc.path, *got, tc.want)
			}
		})
	}
}

func TestLibraryTypeMapsToMediaType(t *testing.T) {
	cases := []struct {
		name        string
		libraryType string
		want        string
	}{
		{"movies are films", "movie", "movie"},
		{"tv is series shaped", "tv", "tv_series"},
		{"documentaries keep their own film type", "documentary", "documentary"},
		{"music albums", "music", "music"},
		{"audiobooks are their own album shape", "audiobooks", "audiobook"},
		{"other videos are catalogued as films", "other", "movie"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapLibraryMediaType(tc.libraryType); got != tc.want {
				t.Errorf("mapLibraryMediaType(%q) = %q, want %q", tc.libraryType, got, tc.want)
			}
		})
	}
}

// Lookups off means no provider traffic, not no metadata, and a manual refresh still goes online
func TestFetchSettingsKeepsTheLocalHalf(t *testing.T) {
	off := false
	full := models.MetadataSettings{ProviderPriority: []string{"local", "tmdb", "omdb"}}
	cases := []struct {
		name      string
		library   *models.Library
		force     bool
		wantLocal bool
	}{
		{"lookups enabled keep the full chain", &models.Library{LibraryType: "movie"}, false, false},
		{"lookups disabled shrink the chain to local", &models.Library{LibraryType: "movie", MetadataSettings: &models.MetadataLibrarySettings{LookupsEnabled: &off}}, false, true},
		{"a manual refresh goes online even with lookups disabled", &models.Library{LibraryType: "movie", MetadataSettings: &models.MetadataLibrarySettings{LookupsEnabled: &off}}, true, false},
		{"an other library never has providers", &models.Library{LibraryType: "other"}, false, true},
		{"not even on a manual refresh", &models.Library{LibraryType: "other"}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, localOnly := fetchSettings(tc.library, full, tc.force)
			if localOnly != tc.wantLocal {
				t.Fatalf("localOnly = %v, want %v", localOnly, tc.wantLocal)
			}
			if tc.wantLocal && (len(got.ProviderPriority) != 1 || got.ProviderPriority[0] != "local") {
				t.Errorf("priority = %v, want only local", got.ProviderPriority)
			}
			if !tc.wantLocal && len(got.ProviderPriority) != 3 {
				t.Errorf("priority = %v, want the full chain", got.ProviderPriority)
			}
		})
	}
}

func TestATitleFromASplitAccentIsStoredWhole(t *testing.T) {
	if got := guessTitleFromFilename("Ame\u0301lie.mkv"); got != "Am\u00e9lie" {
		t.Errorf("title = %q, want the accent joined with its letter", got)
	}
}
