// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the title facts and the trailer link on their way from TMDB into the database and the NFO

package metadata

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestTitleFactsSurviveAnNFORoundTrip(t *testing.T) {
	dir := t.TempDir()
	facts := TitleFacts{Tagline: "Help is coming", Studios: []string{"Legendary Pictures", "Syncopy"}, Director: "Christopher Nolan"}
	moviePath := filepath.Join(dir, "Interstellar.nfo")
	if err := writeMovieNFO(moviePath, &MovieDetails{Title: "Interstellar", TitleFacts: facts}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	movie, err := parseMovieNFO(moviePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := movie.TitleFacts; !got.Equal(facts) {
		t.Errorf("movie facts read back as %+v, want %+v", got, facts)
	}

	showFacts := TitleFacts{Tagline: "Winter is coming", Status: "Ended", Studios: []string{"HBO"}}
	showPath := filepath.Join(dir, "tvshow.nfo")
	if err := writeTVShowNFO(showPath, &TVDetails{Title: "Game of Thrones", TitleFacts: showFacts}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	show, err := ParseTVShowNFO(showPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := show.TitleFacts; !got.Equal(showFacts) {
		t.Errorf("series facts read back as %+v, want %+v", got, showFacts)
	}
}

// Other media servers write one studio element per company, and a rewrite must neither lose nor double them
func TestAForeignNFOKeepsItsStudiosOnceThroughARewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tvshow.nfo")
	foreign := `<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<tvshow>
  <title>Dark</title>
  <status>Ended</status>
  <studio>Netflix</studio>
  <studio>Wiedemann &amp; Berg</studio>
  <lockdata>false</lockdata>
</tvshow>`
	if err := os.WriteFile(path, []byte(foreign), 0o644); err != nil {
		t.Fatal(err)
	}
	show, err := ParseTVShowNFO(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Netflix", "Wiedemann & Berg"}; !reflect.DeepEqual(show.Studios, want) || show.Status != "Ended" {
		t.Fatalf("read studios %v and status %q, want %v and Ended", show.Studios, show.Status, want)
	}

	if err := writeTVShowNFO(path, &TVDetails{Title: "Dark"}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "<studio>"); n != 2 {
		t.Errorf("the rewrite holds %d studio elements, want 2:\n%s", n, raw)
	}
	if n := strings.Count(string(raw), "<status>"); n != 1 {
		t.Errorf("the rewrite holds %d status elements, want 1:\n%s", n, raw)
	}
}

func TestTMDBMovieDetailsCarryTheTitleFacts(t *testing.T) {
	var appended string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appended = r.URL.Query().Get("append_to_response")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id": 157336, "title": "Interstellar", "overview": "A team travels through a wormhole.",
			"tagline": "Mankind was born on Earth.", "status": "Released", "homepage": "https://example.test/interstellar",
			"production_companies": [{"name": "Legendary Pictures"}, {"name": ""}, {"name": "Syncopy"}],
			"credits": {"crew": [{"name": "Hans Zimmer", "job": "Original Music Composer"}, {"name": "Christopher Nolan", "job": "Director"}]}}`)
	}))
	t.Cleanup(srv.Close)
	p := &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}

	details, err := p.GetMovieDetails("157336")
	if err != nil {
		t.Fatal(err)
	}
	want := TitleFacts{
		Tagline:  "Mankind was born on Earth.",
		Status:   "Released",
		Studios:  []string{"Legendary Pictures", "Syncopy"},
		Director: "Christopher Nolan",
		Homepage: "https://example.test/interstellar",
	}
	if got := details.TitleFacts; !got.Equal(want) {
		t.Errorf("facts = %+v, want %+v", got, want)
	}
	if !strings.Contains(appended, "credits") {
		t.Errorf("the details request appended %q, which names no director", appended)
	}
}

func TestTheSidecarKeepsItsFactsAndTheProviderFillsTheRest(t *testing.T) {
	local := &MovieDetails{Title: "Local", Tagline: "From the NFO"}
	remote := &MovieDetails{Title: "Remote", Tagline: "From TMDB", Director: "Someone", Studios: []string{"Studio"}}
	merged := mergeMovieDetails(local, remote)
	want := TitleFacts{Tagline: "From the NFO", Director: "Someone", Studios: []string{"Studio"}}
	if got := merged.TitleFacts; !got.Equal(want) {
		t.Errorf("merged facts = %+v, want %+v", got, want)
	}
}

// The page links one video and never embeds it, so the pick has to be a real trailer on a site the link can open
func TestTheTrailerLinkPicksTheBestTrailer(t *testing.T) {
	videos := func(entries string) tmdbVideos {
		var v tmdbVideos
		if err := json.Unmarshal([]byte(`{"results": [`+entries+`]}`), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name     string
		language string
		entries  string
		want     string
	}{
		{"teasers and clips are no trailer", "en-US",
			`{"key": "t1", "site": "YouTube", "type": "Teaser"}, {"key": "c1", "site": "YouTube", "type": "Clip"}`, ""},
		{"a site the link cannot open is skipped", "en-US",
			`{"key": "x1", "site": "Dailymotion", "type": "Trailer"}, {"key": "v1", "site": "Vimeo", "type": "Trailer"}`, "https://vimeo.com/v1"},
		{"the library language wins over English", "de-CH",
			`{"key": "en1", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "official": true},
			 {"key": "de1", "site": "YouTube", "type": "Trailer", "iso_639_1": "de"}`, "https://www.youtube.com/watch?v=de1"},
		{"an official trailer wins over a fan upload", "en-US",
			`{"key": "fan", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "published_at": "2024-01-01"},
			 {"key": "official", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "official": true, "published_at": "2020-01-01"}`,
			"https://www.youtube.com/watch?v=official"},
		{"among equals the newest wins", "en-US",
			`{"key": "old", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "published_at": "2019-05-01"},
			 {"key": "new", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "published_at": "2021-05-01"}`,
			"https://www.youtube.com/watch?v=new"},
	}
	for _, tc := range cases {
		if got := videos(tc.entries).trailerURL(tc.language); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestTMDBMovieDetailsCarryTheTrailer(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id": 1, "title": "Film", "overview": "Plot.",
			"videos": {"results": [{"key": "abc", "site": "YouTube", "type": "Trailer", "iso_639_1": "fr", "official": true}]}}`)
	}))
	t.Cleanup(srv.Close)
	p := &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL, Language: "fr-FR"}
	details, err := p.GetMovieDetails("1")
	if err != nil {
		t.Fatal(err)
	}
	if details.Trailer != "https://www.youtube.com/watch?v=abc" {
		t.Errorf("trailer = %q", details.Trailer)
	}
	if !strings.Contains(query.Get("append_to_response"), "videos") || query.Get("include_video_language") != "fr,de,en,es,it,null" {
		t.Errorf("the request asked for %q in %q", query.Get("append_to_response"), query.Get("include_video_language"))
	}
}

// An account sees the trailer in its interface language, so the answer keeps the best one of every language it carries
func TestTheTrailersKeepTheBestOfEachLanguage(t *testing.T) {
	var v tmdbVideos
	if err := json.Unmarshal([]byte(`{"results": [
		{"key": "de-fan", "site": "YouTube", "type": "Trailer", "iso_639_1": "de", "published_at": "2024-01-01"},
		{"key": "de-official", "site": "YouTube", "type": "Trailer", "iso_639_1": "DE", "official": true, "published_at": "2020-01-01"},
		{"key": "fr-old", "site": "YouTube", "type": "Trailer", "iso_639_1": "fr", "published_at": "2019-01-01"},
		{"key": "fr-new", "site": "Vimeo", "type": "Trailer", "iso_639_1": "fr", "published_at": "2021-01-01"},
		{"key": "it-teaser", "site": "YouTube", "type": "Teaser", "iso_639_1": "it"},
		{"key": "es-elsewhere", "site": "Dailymotion", "type": "Trailer", "iso_639_1": "es"},
		{"key": "no-language", "site": "YouTube", "type": "Trailer", "iso_639_1": ""}
	]}`), &v); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"de": "https://www.youtube.com/watch?v=de-official", "fr": "https://vimeo.com/fr-new"}
	if got := v.trailersByLanguage(); !maps.Equal(got, want) {
		t.Errorf("trailers = %v, want %v", got, want)
	}
	if got := (tmdbVideos{}).trailersByLanguage(); got != nil {
		t.Errorf("no videos gave %v, want nothing to store", got)
	}
}

func TestTheTrailerForAnAccountFollowsItsInterfaceLanguage(t *testing.T) {
	trailers := map[string]string{"de": "german", "fr": "french"}
	cases := []struct{ name, language, want string }{
		{"a catalog id", "de_CH", "german"},
		{"a language tag", "fr-FR", "french"},
		{"a bare language", "DE", "german"},
		{"a language the title has no trailer in", "it_IT", "library"},
		{"an account without a language", "", "library"},
	}
	for _, tc := range cases {
		if got := TrailerFor(trailers, tc.language, "library"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := TrailerFor(DecodeTrailers(EncodeTrailers(trailers)), "de", ""); got != "german" {
		t.Errorf("the stored column gave %q", got)
	}
	if EncodeTrailers(nil) != "" || DecodeTrailers("") != nil {
		t.Error("a title without trailers stores nothing")
	}
}

func TestTheVideoRequestNamesTheLibraryAndEveryInterfaceLanguage(t *testing.T) {
	cases := []struct{ language, want string }{
		{"ja-JP", "ja,de,en,es,fr,it,null"},
		{"de-CH", "de,en,es,fr,it,null"},
		{"", "de,en,es,fr,it,null"},
	}
	for _, tc := range cases {
		if got := videoLanguages(tc.language); got != tc.want {
			t.Errorf("videoLanguages(%q) = %q, want %q", tc.language, got, tc.want)
		}
	}
}

func TestTMDBSeriesDetailsCarryTheTrailers(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id": 1, "name": "Series", "overview": "Plot.", "seasons": [],
			"videos": {"results": [
				{"key": "en1", "site": "YouTube", "type": "Trailer", "iso_639_1": "en", "official": true},
				{"key": "de1", "site": "YouTube", "type": "Trailer", "iso_639_1": "de"}]}}`)
	}))
	t.Cleanup(srv.Close)
	p := &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL, Language: "en-US"}
	details, err := p.GetTVDetails("1")
	if err != nil {
		t.Fatal(err)
	}
	if details.Trailer != "https://www.youtube.com/watch?v=en1" || details.Trailers["de"] != "https://www.youtube.com/watch?v=de1" {
		t.Errorf("trailer = %q, trailers = %v", details.Trailer, details.Trailers)
	}
	if !strings.Contains(query.Get("append_to_response"), "videos") || query.Get("include_video_language") != "en,de,es,fr,it,null" {
		t.Errorf("the request asked for %q in %q", query.Get("append_to_response"), query.Get("include_video_language"))
	}
}

func TestAServerWithTrailersOffAsksForNoVideos(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id": 1, "title": "Film", "name": "Series", "overview": "Plot.", "seasons": []}`)
	}))
	t.Cleanup(srv.Close)
	off := false
	p := TMDBFor(models.MetadataSettings{ProviderLanguage: "en-US", OnlineTrailers: &off, Providers: models.MetadataProviderKeys{TMDBAPIKey: "test"}})
	p.client, p.baseURL = srv.Client(), srv.URL
	for name, fetch := range map[string]func() error{
		"movie":  func() error { _, err := p.GetMovieDetails("1"); return err },
		"series": func() error { _, err := p.GetTVDetails("1"); return err },
		"cast":   func() error { _, err := p.fetchExtended("movie", "1", DefaultCastLimit); return err },
	} {
		if err := fetch(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(query.Get("append_to_response"), "videos") || query.Has("include_video_language") {
			t.Errorf("%s asked for %q in %q", name, query.Get("append_to_response"), query.Get("include_video_language"))
		}
	}
	if ext, err := p.fetchExtended("movie", "1", DefaultCastLimit); err != nil || ext.TrailersAsked {
		t.Errorf("a fetch without videos reports trailers asked = %v, err = %v", ext != nil && ext.TrailersAsked, err)
	}
	on := TMDBFor(models.MetadataSettings{Providers: models.MetadataProviderKeys{TMDBAPIKey: "test"}})
	if on.SkipTrailers {
		t.Error("trailers are on unless the setting says otherwise")
	}
	on.client, on.baseURL = srv.Client(), srv.URL
	if ext, err := on.fetchExtended("movie", "1", DefaultCastLimit); err != nil || !ext.TrailersAsked {
		t.Errorf("a fetch with videos reports trailers asked = %v, err = %v", ext != nil && ext.TrailersAsked, err)
	}
}
