// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TV twins of the movie chain tests, covering gap filling, the rich-first-hit stop and local-NFO precedence

package metadata

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func stubTMDBTVServer(t *testing.T, calls *int, withPoster bool) *TMDBProvider {
	t.Helper()
	poster := ""
	if withPoster {
		poster = `,"poster_path":"/tv.jpg"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/tv"):
			_, _ = w.Write([]byte(`{"results":[{"id":42,"name":"Gap Show","first_air_date":"2020-01-01"` + poster + `}]}`))
		case strings.HasPrefix(r.URL.Path, "/tv/42"):
			_, _ = w.Write([]byte(`{"id":42,"name":"Gap Show","overview":"From TMDB.","first_air_date":"2020-01-01"` + poster + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func stubTVDBWithPoster(t *testing.T, calls *int) *TVDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			_, _ = w.Write([]byte(`{"data":{"token":"tok"}}`))
			return
		}
		*calls++
		switch {
		case strings.HasPrefix(r.URL.Path, "/search"):
			_, _ = w.Write([]byte(`{"data":[{"tvdb_id":"7","name":"Gap Show","first_air_time":"2020-01-01","image_url":"https://img/tvdb.jpg"}]}`))
		case strings.HasPrefix(r.URL.Path, "/series/7"):
			_, _ = w.Write([]byte(`{"data":{"id":7,"name":"TVDB Name","overview":"From TVDB.","firstAired":"2020-01-01","image":"https://img/tvdb.jpg"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &TVDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func writeTVShowNFOFixture(t *testing.T, inner string) string {
	t.Helper()
	dir := t.TempDir()
	nfo := "<?xml version=\"1.0\"?>\n<tvshow>" + inner + "</tvshow>"
	if err := os.WriteFile(filepath.Join(dir, "tvshow.nfo"), []byte(nfo), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func tvTestSettings() models.MetadataSettings {
	return models.MetadataSettings{
		ProviderPriority: []string{"local", "tmdb", "tvdb"},
		PreferLocal:      true,
		MatchStrictness:  "normal",
	}
}

func TestFetchTVMetadataFillsGapsAcrossProviders(t *testing.T) {
	tmdbCalls, tvdbCalls := 0, 0
	f := &MetadataFetcher{
		tmdb: stubTMDBTVServer(t, &tmdbCalls, false),
		tvdb: stubTVDBWithPoster(t, &tvdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"tmdb", "tvdb"},
			MatchStrictness:  "normal",
		},
	}
	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if details.Title != "Gap Show" {
		t.Fatalf("first provider identity must win, got %q", details.Title)
	}
	if details.Overview != "From TMDB." {
		t.Fatalf("first provider overview must win, got %q", details.Overview)
	}
	if details.PosterURL == nil || *details.PosterURL != "https://img/tvdb.jpg" {
		t.Fatalf("second provider must fill the missing poster, got %v", details.PosterURL)
	}
	if tvdbCalls == 0 {
		t.Fatal("expected the chain to consult tvdb for the missing poster")
	}
}

func TestFetchTVMetadataStopsOnRichFirstHit(t *testing.T) {
	tmdbCalls, tvdbCalls := 0, 0
	f := &MetadataFetcher{
		tmdb: stubTMDBTVServer(t, &tmdbCalls, true),
		tvdb: stubTVDBWithPoster(t, &tvdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"tmdb", "tvdb"},
			MatchStrictness:  "normal",
		},
	}
	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if details.PosterURL == nil {
		t.Fatal("expected poster from tmdb")
	}
	if tvdbCalls != 0 {
		t.Fatalf("rich first hit must not consult later providers, tvdb calls = %d", tvdbCalls)
	}
}

func TestFetchTVMetadataLockedNFOSkipsRemote(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><lockdata>true</lockdata>")

	tmdbCalls := 0
	f := &MetadataFetcher{tmdb: stubTMDBTVServer(t, &tmdbCalls, true), settings: tvTestSettings()}

	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatalf("FetchTVMetadata: %v", err)
	}
	if tmdbCalls != 0 {
		t.Error("remote provider was queried despite lockdata")
	}
	if details.Title != "My Curated Show" {
		t.Errorf("Name = %q, want the locked NFO title", details.Title)
	}
	if !details.Locked {
		t.Error("Locked = false, want true")
	}
}

func TestFetchTVMetadataMergesLocalOverRemote(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title>")

	tmdbCalls := 0
	f := &MetadataFetcher{tmdb: stubTMDBTVServer(t, &tmdbCalls, true), settings: tvTestSettings()}

	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatalf("FetchTVMetadata: %v", err)
	}
	if tmdbCalls == 0 {
		t.Fatal("remote provider was not queried for the incomplete NFO")
	}
	if details.Title != "My Curated Show" {
		t.Errorf("Name = %q, want the curated local title", details.Title)
	}
	if details.Overview != "From TMDB." {
		t.Errorf("Overview = %q, want the remote overview", details.Overview)
	}
	if details.ID != "42" {
		t.Errorf("ID = %q, want the remote identity", details.ID)
	}
}

func TestFetchTVMetadataForceRemoteReplacesEverything(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><lockdata>true</lockdata>")

	tmdbCalls := 0
	f := &MetadataFetcher{tmdb: stubTMDBTVServer(t, &tmdbCalls, true), settings: tvTestSettings()}
	f.ForceRemote()

	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatalf("FetchTVMetadata: %v", err)
	}
	if tmdbCalls == 0 {
		t.Fatal("remote provider was not queried under ForceRemote")
	}
	if details.Title != "Gap Show" {
		t.Errorf("Name = %q, want the remote title", details.Title)
	}
	if details.Locked {
		t.Error("Locked = true, want false: ForceRemote ignores the sidecar")
	}
}

// From the second scan on, Matinee's own tvshow.nfo always carries a title and plot, which must not skip the providers
func TestFetchTVMetadataCompleteNFOStillFillsGaps(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><plot>Written by the first scan.</plot>")

	tmdbCalls := 0
	f := &MetadataFetcher{tmdb: stubTMDBTVServer(t, &tmdbCalls, true), settings: tvTestSettings()}

	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatalf("FetchTVMetadata: %v", err)
	}
	if tmdbCalls == 0 {
		t.Fatal("a sidecar with a title and a plot suppressed the provider entirely")
	}
	// What the sidecar has stays the viewer's, what it lacks arrives
	if details.Title != "My Curated Show" {
		t.Errorf("Name = %q, want the local title to keep winning", details.Title)
	}
	if details.Overview != "Written by the first scan." {
		t.Errorf("Overview = %q, want the local plot to keep winning", details.Overview)
	}
	if details.PosterURL == nil {
		t.Error("PosterURL is still empty, want the one the provider has")
	}
	if details.ID != "42" {
		t.Errorf("ID = %q, want the remote identity so cast and episodes become reachable", details.ID)
	}
}

// PreferLocal decides which side wins the merge, not whether the providers run at all
func TestFetchTVMetadataRemoteWinsWithoutPreferLocal(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><plot>Written by the first scan.</plot>")

	settings := tvTestSettings()
	settings.PreferLocal = false
	tmdbCalls := 0
	f := &MetadataFetcher{tmdb: stubTMDBTVServer(t, &tmdbCalls, true), settings: settings}

	details, _, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatalf("FetchTVMetadata: %v", err)
	}
	if details.Title != "Gap Show" {
		t.Errorf("Name = %q, want the provider title", details.Title)
	}
	if details.Overview != "From TMDB." {
		t.Errorf("Overview = %q, want the provider overview", details.Overview)
	}
}
