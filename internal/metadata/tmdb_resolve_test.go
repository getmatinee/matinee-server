// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Items matched by TVDB or OMDb must be tied back to a TMDB id, or they never get cast, age certifications or episode text

package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func stubFindServer(t *testing.T, calls *[]string) *TMDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls = append(*calls, r.URL.Path+"?"+r.URL.Query().Get("external_source"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/find/tt11092142"):
			_, _ = w.Write([]byte(`{"tv_results":[{"id":94252}],"movie_results":[]}`))
		case strings.HasSuffix(r.URL.Path, "/find/tt0110912"):
			_, _ = w.Write([]byte(`{"tv_results":[],"movie_results":[{"id":680}]}`))
		case strings.HasSuffix(r.URL.Path, "/find/370452"):
			_, _ = w.Write([]byte(`{"tv_results":[{"id":94252}],"movie_results":[]}`))
		default:
			_, _ = w.Write([]byte(`{"tv_results":[],"movie_results":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	return &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func TestResolveTMDBIDFromOtherCatalogues(t *testing.T) {
	cases := []struct {
		name     string
		ids      StoredIDs
		isSeries bool
		want     string
	}{
		{"a stored id is used as it stands", StoredIDs{TMDBID: 42}, false, "42"},
		{"a series known only by its IMDb id", StoredIDs{IMDBID: "tt11092142"}, true, "94252"},
		{"a film known only by its IMDb id", StoredIDs{IMDBID: "tt0110912"}, false, "680"},
		{"a series known only by its TVDB id", StoredIDs{TVDBID: 370452}, true, "94252"},
		{"nothing to go on", StoredIDs{}, true, ""},
		{"an IMDb id TMDB does not know", StoredIDs{IMDBID: "tt0000000"}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			got, ok := ResolveTMDBIDWith(stubFindServer(t, &calls), tc.ids, tc.isSeries)
			if tc.want == "" {
				if ok {
					t.Errorf("resolved %q, want nothing", got)
				}
				return
			}
			if !ok || got != tc.want {
				t.Errorf("resolved %q ok=%v, want %q", got, ok, tc.want)
			}
		})
	}
}

// Sweeps call this per item, so a stored id must not cost a request
func TestResolveTMDBIDDoesNotCallOutForAStoredID(t *testing.T) {
	var calls []string
	if _, ok := ResolveTMDBIDWith(stubFindServer(t, &calls), StoredIDs{TMDBID: 42, IMDBID: "tt11092142"}, true); !ok {
		t.Fatal("a stored id did not resolve")
	}
	if len(calls) != 0 {
		t.Errorf("the resolver made %d requests for an id it already had: %v", len(calls), calls)
	}
}

func TestResolveTMDBIDIgnoresTVDBForFilms(t *testing.T) {
	var calls []string
	if got, ok := ResolveTMDBIDWith(stubFindServer(t, &calls), StoredIDs{TVDBID: 370452}, false); ok {
		t.Errorf("a film resolved %q from a TVDB id", got)
	}
	if len(calls) != 0 {
		t.Errorf("a TVDB lookup was made for a film: %v", calls)
	}
}
