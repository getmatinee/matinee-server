// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// By-id lookups outside a fetcher must follow the job context, or a cancelled job keeps its provider request in flight

package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestByIDLookupsStopOnCancelledContext(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"id":1,"data":{"token":"t","id":"1"},"tv_results":[{"id":1}]}`))
	}))
	t.Cleanup(srv.Close)
	tmdb := &TMDBProvider{APIKey: "byid-test", client: srv.Client(), baseURL: srv.URL}
	tvdb := &TVDBProvider{APIKey: "byid-test-" + t.Name(), client: srv.Client(), baseURL: srv.URL}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name   string
		lookup func() error
	}{
		{"a movie by TMDB id", func() error {
			_, err := tmdb.WithContext(ctx).GetMovieDetails("680")
			return err
		}},
		{"a series by TMDB id", func() error {
			_, err := tmdb.WithContext(ctx).GetTVDetails("94252")
			return err
		}},
		{"a series by TVDB id", func() error {
			_, err := tvdb.WithContext(ctx).GetTVDetails("370452")
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.lookup(); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the context error", err)
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("the provider was reached %d times under a cancelled context", n)
			}
		})
	}

	if got, ok := ResolveTMDBIDWith(tmdb.WithContext(ctx), StoredIDs{IMDBID: "tt11092142"}, true); ok || hits.Load() != 0 {
		t.Errorf("the resolver answered %q under a cancelled context after %d requests", got, hits.Load())
	}
	if _, err := tmdb.GetMovieDetails("680"); err != nil {
		t.Errorf("the original provider must keep working under Background: %v", err)
	}
}
