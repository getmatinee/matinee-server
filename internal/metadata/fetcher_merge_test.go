// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for local-NFO precedence in the fetch loop, covering lockdata, the local-wins merge and the ForceRemote re-identify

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

func stubTMDBMovieServer(t *testing.T, called *bool) *TMDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*called = true
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/movie"):
			_, _ = w.Write([]byte(`{"results":[{"id":42,"title":"Remote Title","release_date":"2020-01-01"}]}`))
		case strings.HasPrefix(r.URL.Path, "/movie/42"):
			_, _ = w.Write([]byte(`{"id":42,"title":"Remote Title","overview":"Remote overview.","release_date":"2020-01-01"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func writeMovieNFOFixture(t *testing.T, dir, inner string) string {
	t.Helper()
	nfo := "<?xml version=\"1.0\"?>\n<movie>" + inner + "</movie>"
	if err := os.WriteFile(filepath.Join(dir, "movie.nfo"), []byte(nfo), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "Remote Title.mkv")
}

func testSettings() models.MetadataSettings {
	return models.MetadataSettings{
		ProviderPriority: []string{"local", "tmdb"},
		PreferLocal:      true,
	}
}

func TestFetchMovieMetadataLockedNFOSkipsRemote(t *testing.T) {
	dir := t.TempDir()
	video := writeMovieNFOFixture(t, dir, "<title>My Curated Title</title><lockdata>true</lockdata>")

	called := false
	f := &MetadataFetcher{tmdb: stubTMDBMovieServer(t, &called), settings: testSettings()}

	details, _, _, err := f.FetchMovieMetadata("Remote Title", nil, video)
	if err != nil {
		t.Fatalf("FetchMovieMetadata: %v", err)
	}
	if called {
		t.Error("remote provider was queried despite lockdata")
	}
	if details.Title != "My Curated Title" {
		t.Errorf("Title = %q, want the locked NFO title", details.Title)
	}
	if !details.Locked {
		t.Error("Locked = false, want true")
	}
}

func TestFetchMovieMetadataMergesLocalOverRemote(t *testing.T) {
	dir := t.TempDir()
	video := writeMovieNFOFixture(t, dir, "<title>My Curated Title</title>")

	called := false
	f := &MetadataFetcher{tmdb: stubTMDBMovieServer(t, &called), settings: testSettings()}

	details, _, _, err := f.FetchMovieMetadata("Remote Title", nil, video)
	if err != nil {
		t.Fatalf("FetchMovieMetadata: %v", err)
	}
	if !called {
		t.Fatal("remote provider was not queried for the incomplete NFO")
	}
	if details.Title != "My Curated Title" {
		t.Errorf("Title = %q, want the curated local title", details.Title)
	}
	if details.Overview != "Remote overview." {
		t.Errorf("Overview = %q, want the remote overview", details.Overview)
	}
	if details.ID != "42" {
		t.Errorf("ID = %q, want the remote identity", details.ID)
	}
}

func TestFetchMovieMetadataForceRemoteReplacesEverything(t *testing.T) {
	dir := t.TempDir()
	video := writeMovieNFOFixture(t, dir, "<title>My Curated Title</title><lockdata>true</lockdata>")

	called := false
	f := &MetadataFetcher{tmdb: stubTMDBMovieServer(t, &called), settings: testSettings()}
	f.ForceRemote()

	details, _, _, err := f.FetchMovieMetadata("Remote Title", nil, video)
	if err != nil {
		t.Fatalf("FetchMovieMetadata: %v", err)
	}
	if !called {
		t.Fatal("remote provider was not queried under ForceRemote")
	}
	if details.Title != "Remote Title" {
		t.Errorf("Title = %q, want the remote title", details.Title)
	}
	if details.Locked {
		t.Error("Locked = true, want false: ForceRemote ignores the sidecar")
	}
}

func TestMergeMovieDetails(t *testing.T) {
	rating := 7.5
	local := &MovieDetails{Title: "Local", Rating: &rating, Locked: true}
	remote := &MovieDetails{ID: "42", Title: "Remote", Overview: "Remote overview.", Genres: []string{"Drama"}}

	merged := mergeMovieDetails(local, remote)
	if merged.ID != "42" {
		t.Errorf("ID = %q, want remote identity", merged.ID)
	}
	if merged.Title != "Local" {
		t.Errorf("Title = %q, want local", merged.Title)
	}
	if merged.Overview != "Remote overview." {
		t.Errorf("Overview = %q, want remote fill", merged.Overview)
	}
	if merged.Rating == nil || *merged.Rating != rating {
		t.Error("Rating lost in merge")
	}
	if len(merged.Genres) != 1 || merged.Genres[0] != "Drama" {
		t.Errorf("Genres = %v, want remote fill", merged.Genres)
	}
	if !merged.Locked {
		t.Error("Locked flag lost in merge")
	}
	if got := mergeMovieDetails(nil, remote); got != remote {
		t.Error("nil local must pass remote through")
	}
	if got := mergeMovieDetails(local, nil); got != local {
		t.Error("nil remote must pass local through")
	}
}

func TestMergeTVDetails(t *testing.T) {
	local := &TVDetails{Title: "Local Show", Locked: true}
	remote := &TVDetails{ID: "7", Title: "Remote Show", Overview: "Remote overview.", Seasons: []SeasonInfo{{SeasonNumber: 1}}}

	merged := mergeTVDetails(local, remote)
	if merged.Title != "Local Show" {
		t.Errorf("Name = %q, want local", merged.Title)
	}
	if merged.Overview != "Remote overview." {
		t.Errorf("Overview = %q, want remote fill", merged.Overview)
	}
	if len(merged.Seasons) != 1 {
		t.Error("remote season structure lost in merge")
	}
	if !merged.Locked {
		t.Error("Locked flag lost in merge")
	}
}

func TestMusicProviderOrder(t *testing.T) {
	order := func(priority ...string) []string {
		f := &MetadataFetcher{settings: models.MetadataSettings{ProviderPriority: priority}}
		return f.musicProviderOrder()
	}
	got := order("local", "tmdb", "musicbrainz", "audiodb")
	if len(got) != 2 || got[0] != "musicbrainz" || got[1] != "audiodb" {
		t.Errorf("configured music order = %v, want [musicbrainz audiodb], nothing appended", got)
	}
	got = order("local", "tmdb", "tvdb")
	if len(got) != 0 {
		t.Errorf("a list without music providers = %v, want none", got)
	}
	got = order("discogs", "musicbrainz")
	if len(got) != 2 || got[0] != "discogs" || got[1] != "musicbrainz" {
		t.Errorf("explicit music order = %v, want [discogs musicbrainz]", got)
	}
}

// Movies and series share one merge, so every shared field follows the same rule whichever kind carries it
func TestTitleMergeRulesHoldForMoviesAndSeries(t *testing.T) {
	localRating, remoteRating, votes := 7.5, 5.0, 100
	local := TitleDetails{Title: "Local", Rating: &localRating, Locked: true}
	remote := TitleDetails{ID: "9", Title: "Remote", Overview: "Remote overview.", Rating: &remoteRating, RatingVotes: &votes, Genres: []string{"Drama"}, TMDBID: "9"}
	runtime := 120
	cases := []struct {
		kind  string
		merge func() TitleDetails
	}{
		{"movie", func() TitleDetails {
			merged := mergeMovieDetails(&MovieDetails{TitleDetails: local, Runtime: &runtime}, &MovieDetails{TitleDetails: remote})
			if merged.Runtime == nil || *merged.Runtime != 120 {
				t.Errorf("movie: the local runtime was lost")
			}
			return merged.TitleDetails
		}},
		{"series", func() TitleDetails {
			merged := mergeTVDetails(&TVDetails{TitleDetails: local, Seasons: []SeasonInfo{{SeasonNumber: 1}}}, &TVDetails{TitleDetails: remote})
			if len(merged.Seasons) != 1 {
				t.Errorf("series: the local seasons did not fill the remote gap")
			}
			return merged.TitleDetails
		}},
	}
	for _, tc := range cases {
		merged := tc.merge()
		if merged.Title != "Local" || merged.Overview != "Remote overview." || merged.TMDBID != "9" || len(merged.Genres) != 1 {
			t.Errorf("%s: local fields must win and remote ones fill the gaps: %+v", tc.kind, merged)
		}
		if merged.Rating == nil || *merged.Rating != 7.5 || merged.RatingVotes != nil {
			t.Errorf("%s: a rating must travel with its own vote count", tc.kind)
		}
		if !merged.Locked {
			t.Errorf("%s: a locked side must lock the result", tc.kind)
		}
	}
}

func TestOnlyATitleWithOverviewAndPosterIsRichForEitherKind(t *testing.T) {
	poster := "https://image.example/p.jpg"
	cases := []struct {
		name    string
		details TitleDetails
		want    bool
	}{
		{"title, overview and poster are rich", TitleDetails{Title: "T", Overview: "O", PosterURL: &poster}, true},
		{"a missing poster is not rich", TitleDetails{Title: "T", Overview: "O"}, false},
		{"a blank title is not rich", TitleDetails{Title: "  ", Overview: "O", PosterURL: &poster}, false},
		{"a blank overview is not rich", TitleDetails{Title: "T", Overview: " ", PosterURL: &poster}, false},
	}
	for _, tc := range cases {
		if got := isMovieDetailsRich(&MovieDetails{TitleDetails: tc.details}); got != tc.want {
			t.Errorf("movie, %s: rich = %v", tc.name, got)
		}
		if got := isTVDetailsRich(&TVDetails{TitleDetails: tc.details}); got != tc.want {
			t.Errorf("series, %s: rich = %v", tc.name, got)
		}
	}
	if isMovieDetailsRich(nil) || isTVDetailsRich(nil) {
		t.Error("no answer yet counts as rich")
	}
}

func TestStoredMatchWinsOverConflictingTagAndSidecar(t *testing.T) {
	dir := t.TempDir()
	writeMovieNFOFixture(t, dir, "<title>Wrong Movie</title><tmdbid>23</tmdbid><lockdata>true</lockdata>")
	called := false
	f := &MetadataFetcher{tmdb: stubTMDBMovieServer(t, &called), settings: testSettings(), StoredTitleIDs: ProviderIDs{TMDB: "42"}}
	details, provider, _, err := f.FetchMovieMetadata("Wrong Movie", nil, filepath.Join(dir, "Wrong Movie [tmdb-23].mkv"))
	if err != nil || details == nil || details.Title != "Remote Title" || details.IDs(provider).TMDB != "42" || details.Locked {
		t.Fatalf("stored movie match changed: %+v, %v", details, err)
	}

	show := writeTVShowNFOFixture(t, "<title>Wrong Show</title><tmdbid>23</tmdbid><lockdata>true</lockdata>")
	calls := 0
	f.tmdb = stubTMDBTVServer(t, &calls, true)
	tv, provider, _, err := f.FetchTVMetadata("Wrong Show", nil, show)
	if err != nil || tv == nil || tv.Title != "Gap Show" || tv.IDs(provider).TMDB != "42" || tv.Locked {
		t.Fatalf("stored series match changed: %+v, %v", tv, err)
	}
}

func TestFirstScanKeepsCompatibleLockedSidecarIDs(t *testing.T) {
	dir := t.TempDir()
	writeMovieNFOFixture(t, dir, "<title>Curated</title><tmdbid>42</tmdbid><lockdata>true</lockdata>")
	f := &MetadataFetcher{settings: testSettings()}
	details, provider, _, err := f.FetchMovieMetadata("Film", nil, filepath.Join(dir, "Film [tmdb-42].mkv"))
	if err != nil || details == nil || !details.Locked || details.IDs(provider).TMDB != "42" {
		t.Fatalf("lost identity of a locked first import: %+v, %v", details, err)
	}
}
