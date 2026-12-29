// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the completeness-driven provider chain, from gap filling and the early stop to the Discogs mapping

package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func stubTMDBWithoutPoster(t *testing.T, calls *int) *TMDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/movie"):
			_, _ = w.Write([]byte(`{"results":[{"id":42,"title":"Gap Movie","release_date":"2020-01-01"}]}`))
		case strings.HasPrefix(r.URL.Path, "/movie/42"):
			_, _ = w.Write([]byte(`{"id":42,"title":"Gap Movie","overview":"From TMDB.","release_date":"2020-01-01"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func stubOMDbWithPoster(t *testing.T, calls *int) *OMDbProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.URL.Query().Get("s") != "" {
			_, _ = w.Write([]byte(`{"Search":[{"imdbID":"tt1","Title":"Gap Movie","Year":"2020","Poster":"https://img/omdb.jpg"}],"Response":"True"}`))
			return
		}
		_, _ = w.Write([]byte(`{"imdbID":"tt1","Title":"OMDb Title","Year":"2020","Plot":"From OMDb.","Poster":"https://img/omdb.jpg","Response":"True"}`))
	}))
	t.Cleanup(srv.Close)
	return &OMDbProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func TestFetchMovieMetadataFillsGapsAcrossProviders(t *testing.T) {
	tmdbCalls, omdbCalls := 0, 0
	f := &MetadataFetcher{
		tmdb: stubTMDBWithoutPoster(t, &tmdbCalls),
		omdb: stubOMDbWithPoster(t, &omdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"tmdb", "omdb"},
			MatchStrictness:  "normal",
		},
	}
	details, _, _, err := f.FetchMovieMetadata("Gap Movie", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if details.Title != "Gap Movie" {
		t.Fatalf("first provider identity must win, got %q", details.Title)
	}
	if details.Overview != "From TMDB." {
		t.Fatalf("first provider overview must win, got %q", details.Overview)
	}
	if details.PosterURL == nil || *details.PosterURL != "https://img/omdb.jpg" {
		t.Fatalf("second provider must fill the missing poster, got %v", details.PosterURL)
	}
	if omdbCalls == 0 {
		t.Fatal("expected the chain to consult omdb for the missing poster")
	}
}

func TestFetchMovieMetadataStopsOnRichFirstHit(t *testing.T) {
	tmdbCalls, omdbCalls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbCalls++
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/movie"):
			_, _ = w.Write([]byte(`{"results":[{"id":42,"title":"Rich Movie","release_date":"2020-01-01","poster_path":"/p.jpg"}]}`))
		case strings.HasPrefix(r.URL.Path, "/movie/42"):
			_, _ = w.Write([]byte(`{"id":42,"title":"Rich Movie","overview":"Complete.","release_date":"2020-01-01","poster_path":"/p.jpg"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	f := &MetadataFetcher{
		tmdb: &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL},
		omdb: stubOMDbWithPoster(t, &omdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"tmdb", "omdb"},
			MatchStrictness:  "normal",
		},
	}
	details, _, _, err := f.FetchMovieMetadata("Rich Movie", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if details.PosterURL == nil {
		t.Fatal("expected poster from tmdb")
	}
	if omdbCalls != 0 {
		t.Fatalf("rich first hit must not consult later providers, omdb calls = %d", omdbCalls)
	}
}

func TestFillAlbumDetailsKeepsIdentity(t *testing.T) {
	poster := "https://img/cover.jpg"
	acc := &AlbumDetails{ID: "first", Title: "Big Money", Artist: "The Borderlines"}
	next := &AlbumDetails{ID: "second", Title: "Other", Artist: "Other", PosterURL: &poster, Genres: []string{"Rock"}}
	merged := fillAlbumDetails(acc, next)
	if merged.ID != "first" || merged.Title != "Big Money" || merged.Artist != "The Borderlines" {
		t.Fatalf("identity must stay with the first contributor: %+v", merged)
	}
	if merged.PosterURL == nil || len(merged.Genres) != 1 {
		t.Fatalf("gaps must be filled from the later provider: %+v", merged)
	}
	if !isAlbumDetailsRich(merged, "music") {
		t.Fatal("merged album should now be rich")
	}
	if isAlbumDetailsRich(merged, "audiobook") {
		t.Fatal("an audiobook without an overview must keep walking the chain")
	}
	merged.Overview = "A story."
	if !isAlbumDetailsRich(merged, "audiobook") {
		t.Fatal("audiobook with overview, cover and genres should be rich")
	}
}

func TestDiscogsSearchAlbumMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/database/search") {
			_, _ = w.Write([]byte(`{"results":[{"id":11633891,"title":"The Borderlines (2) - Big Money","year":"2004","genre":["Rock"],"thumb":""}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	p := &DiscogsProvider{token: "token", client: srv.Client(), baseURL: srv.URL}
	results, err := p.SearchAlbum("The Borderlines", "Big Money", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected one result, got %d", len(results))
	}
	r := results[0]
	if r.ID != "11633891" || r.Title != "Big Money" || r.Artist != "The Borderlines" {
		t.Fatalf("unexpected mapping: %+v", r)
	}
	if r.ReleaseDate == nil || r.ReleaseDate.Year() != 2004 {
		t.Fatalf("year must parse: %v", r.ReleaseDate)
	}
	if r.PosterURL != nil {
		t.Fatal("empty thumb must not become a poster URL")
	}
}

func TestDiscogsGetAlbumDetailsMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/releases/11633891") {
			_, _ = w.Write([]byte(`{"id":11633891,"title":"Big Money","year":2004,"artists":[{"name":"The Borderlines (2)"}],"genres":["Rock"],"styles":["Rock & Roll","rock"],"images":[{"type":"secondary","uri":"https://i/2.jpg"},{"type":"primary","uri":"https://i/1.jpg"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	p := &DiscogsProvider{client: srv.Client(), baseURL: srv.URL}
	d, err := p.GetAlbumDetails("11633891")
	if err != nil {
		t.Fatal(err)
	}
	if d.Artist != "The Borderlines" {
		t.Fatalf("artist suffix must be stripped, got %q", d.Artist)
	}
	if d.PosterURL == nil || *d.PosterURL != "https://i/1.jpg" {
		t.Fatalf("primary image must win, got %v", d.PosterURL)
	}
	if len(d.Genres) != 2 {
		t.Fatalf("genres+styles must dedupe case-insensitively, got %v", d.Genres)
	}
	if d.ReleaseDate == nil || d.ReleaseDate.Year() != 2004 {
		t.Fatalf("year must map, got %v", d.ReleaseDate)
	}
}

func TestPickBestAlbumRejectsContradictingArtist(t *testing.T) {
	results := []SearchResult{{ID: "1", Title: "Big Money", Artist: "Village Pistols"}}
	if _, ok := pickBestAlbum(results, AlbumQuery{Artist: "The Borderlines", Album: "Big Money"}, "normal"); ok {
		t.Fatal("a same-titled album by a different artist must not match")
	}
	withMatch := append(results, SearchResult{ID: "2", Title: "Big Money", Artist: "The Borderlines (2)"})
	best, ok := pickBestAlbum(withMatch, AlbumQuery{Artist: "The Borderlines", Album: "Big Money"}, "normal")
	if !ok || best.ID != "2" {
		t.Fatalf("agreeing artist must win, got (%q, %v)", best.ID, ok)
	}
	artistless := []SearchResult{{ID: "3", Title: "Big Money", Artist: ""}}
	if _, ok := pickBestAlbum(artistless, AlbumQuery{Artist: "The Borderlines", Album: "Big Money"}, "normal"); !ok {
		t.Fatal("artist-less candidates must survive when nothing agrees")
	}
}
