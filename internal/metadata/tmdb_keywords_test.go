// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TMDB keywords ride along on the detail fetches and survive the two array keys TMDB uses for one list

package metadata

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestTMDBReadsKeywordsFromBothPayloadShapes(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		body    string
		details func(*TMDBProvider) ([]string, error)
	}{
		{
			name: "a movie spells the array keywords",
			path: "/movie/42",
			body: `{"id":42,"title":"Loop","keywords":{"keywords":[{"id":1,"name":"time loop"},{"id":2,"name":"heist"}]}}`,
			details: func(p *TMDBProvider) ([]string, error) {
				d, err := p.GetMovieDetails("42")
				if err != nil {
					return nil, err
				}
				return d.Keywords, nil
			},
		},
		{
			name: "a series spells the very same array results",
			path: "/tv/42",
			body: `{"id":42,"name":"Loop","keywords":{"results":[{"id":1,"name":"time loop"},{"id":2,"name":"heist"}]}}`,
			details: func(p *TMDBProvider) ([]string, error) {
				d, err := p.GetTVDetails("42")
				if err != nil {
					return nil, err
				}
				return d.Keywords, nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var appended string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					http.NotFound(w, r)
					return
				}
				appended = r.URL.Query().Get("append_to_response")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			keywords, err := tc.details(&TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL})
			if err != nil {
				t.Fatalf("fetch details: %v", err)
			}
			if want := []string{"time loop", "heist"}; !slices.Equal(keywords, want) {
				t.Errorf("keywords = %v, want %v", keywords, want)
			}
			// Appending them is the point, because a separate keywords call would cost an extra request
			if !strings.Contains(appended, "keywords") {
				t.Errorf("append_to_response = %q, want the keywords appended to the detail fetch", appended)
			}
		})
	}
}
