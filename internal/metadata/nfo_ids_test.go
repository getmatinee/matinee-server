// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Provider attribution and preservation of foreign NFO identifiers across imports and rewrites

package metadata

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNFOUniqueProviderIDsSurviveImportAndRewrite(t *testing.T) {
	cases := []struct {
		name, body string
		want       ProviderIDs
	}{
		{"provider attribution", `<uniqueid type="tvdb" default="true"> 731 </uniqueid><uniqueid type="tmdb"> 42 </uniqueid><uniqueid type="imdb"> tt1234567 </uniqueid>`, ProviderIDs{TMDB: "42", TVDB: "731", IMDB: "tt1234567"}},
		{"explicit tags take precedence", `<tmdbid> 12 </tmdbid><tvdbid> 13 </tvdbid><imdbid> tt7654321 </imdbid><uniqueid type="tmdb" default="true">42</uniqueid><uniqueid type="tvdb">731</uniqueid><uniqueid type="imdb">tt1234567</uniqueid>`, ProviderIDs{TMDB: "12", TVDB: "13", IMDB: "tt7654321"}},
		{"first nonempty default wins", `<uniqueid type="tmdb" default="true"> </uniqueid><uniqueid type="tmdb">1</uniqueid><uniqueid type=" TMDB " default="TRUE">2</uniqueid><uniqueid type="tmdb" default="true">3</uniqueid>`, ProviderIDs{TMDB: "2"}},
		{"first nonempty fallback wins", `<tmdbid> </tmdbid><uniqueid type="tmdb"> </uniqueid><uniqueid type="tmdb">2</uniqueid><uniqueid type="tmdb">3</uniqueid>`, ProviderIDs{TMDB: "2"}},
		{"unattributed and unknown IDs are never guessed", `<uniqueid default="true">42</uniqueid><uniqueid type="home">731</uniqueid><uniqueid type="tvdb">13</uniqueid>`, ProviderIDs{TVDB: "13"}},
	}
	for _, kind := range []string{"movie", "tvshow"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), kind+".nfo")
				if err := os.WriteFile(path, []byte("<"+kind+"><title>Fixture</title>"+tc.body+"</"+kind+">"), 0600); err != nil {
					t.Fatal(err)
				}
				for pass := range 2 {
					var ids ProviderIDs
					if kind == "movie" {
						details, err := parseMovieNFO(path)
						if err != nil {
							t.Fatal(err)
						}
						ids = details.IDs("local")
						if details.ID != tc.want.TMDB {
							t.Errorf("polymorphic ID %q contains another provider", details.ID)
						}
						if err := writeMovieNFO(path, details, ids, ArtworkPaths{}, NFOMeta{}); err != nil {
							t.Fatal(err)
						}
					} else {
						details, err := ParseTVShowNFO(path)
						if err != nil {
							t.Fatal(err)
						}
						ids = details.IDs("local")
						if details.ID != tc.want.TMDB {
							t.Errorf("polymorphic ID %q contains another provider", details.ID)
						}
						if err := writeTVShowNFO(path, details, ids, ArtworkPaths{}, NFOMeta{}); err != nil {
							t.Fatal(err)
						}
					}
					if ids != tc.want {
						t.Errorf("pass %d IDs %+v, want %+v", pass, ids, tc.want)
					}
				}
			})
		}
	}
}

func TestNFORewriteUpdatesKnownUniqueIDsAndPreservesUnknownAttributes(t *testing.T) {
	for _, kind := range []string{"movie", "tvshow"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), kind+".nfo")
			source := `<` + kind + `><title>Fixture</title><uniqueid type="tmdb" default="true" source="curated">1</uniqueid><uniqueid type="home" default="false" source="private">local-2</uniqueid><tag custom="keep">Family</tag></` + kind + `>`
			if err := os.WriteFile(path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			ids := ProviderIDs{TMDB: "99"}
			var err error
			if kind == "movie" {
				err = writeMovieNFO(path, &MovieDetails{Title: "Updated"}, ids, ArtworkPaths{}, NFOMeta{})
			} else {
				err = writeTVShowNFO(path, &TVDetails{Title: "Updated"}, ids, ArtworkPaths{}, NFOMeta{})
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var raw struct {
				IDs []nfoUniqueID `xml:"uniqueid"`
			}
			if err := xml.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			want := []nfoUniqueID{
				{Type: "tmdb", Default: "true", Value: "99", Attrs: []xml.Attr{{Name: xml.Name{Local: "source"}, Value: "curated"}}},
				{Type: "home", Default: "false", Value: "local-2", Attrs: []xml.Attr{{Name: xml.Name{Local: "source"}, Value: "private"}}},
			}
			if !reflect.DeepEqual(raw.IDs, want) {
				t.Errorf("rewritten IDs %+v, want %+v", raw.IDs, want)
			}
			if !strings.Contains(string(data), `<tag custom="keep">Family</tag>`) {
				t.Error("unknown element lost its attributes")
			}
		})
	}
}
