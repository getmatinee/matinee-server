// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the id attribution contract, where the source provider decides the column and NFO element an id may go to

package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

var testMediaUUID = uuid.New()

func TestProviderIDsAttribution(t *testing.T) {
	imdb := "tt0111161"
	cases := []struct {
		name     string
		details  *MovieDetails
		provider string
		want     ProviderIDs
	}{
		{
			name:     "tmdb match owns tmdb_id",
			details:  &MovieDetails{ID: "500"},
			provider: "tmdb",
			want:     ProviderIDs{TMDB: "500"},
		},
		{
			name:     "tvdb match owns tvdb_id and claims no tmdb key",
			details:  &MovieDetails{ID: "7"},
			provider: "tvdb",
			want:     ProviderIDs{TVDB: "7"},
		},
		{
			name:     "omdb match owns the imdb key",
			details:  &MovieDetails{ID: imdb, IMDBID: &imdb},
			provider: "omdb",
			want:     ProviderIDs{IMDB: imdb},
		},
		{
			name:     "plugin token contributes nothing",
			details:  &MovieDetails{ID: "anilist-9253"},
			provider: "myplugin",
			want:     ProviderIDs{},
		},
		{
			name:     "sidecar key survives a match by another provider",
			details:  &MovieDetails{ID: "7", TMDBID: "123"},
			provider: "tvdb",
			want:     ProviderIDs{TMDB: "123", TVDB: "7"},
		},
		{
			name:     "local-only match keeps the sidecar tmdb key",
			details:  &MovieDetails{ID: "123", TMDBID: "123"},
			provider: localDetailsProvider,
			want:     ProviderIDs{TMDB: "123"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.details.IDs(tc.provider); got != tc.want {
				t.Errorf("MovieDetails.IDs(%q) = %+v, want %+v", tc.provider, got, tc.want)
			}
			tv := &TVDetails{ID: tc.details.ID, TMDBID: tc.details.TMDBID, IMDBID: tc.details.IMDBID}
			if got := tv.IDs(tc.provider); got != tc.want {
				t.Errorf("TVDetails.IDs(%q) = %+v, want %+v", tc.provider, got, tc.want)
			}
		})
	}
}

func TestSetProviderIDsColumns(t *testing.T) {
	cases := []struct {
		name string
		ids  ProviderIDs
		want map[string]any
	}{
		{
			name: "tvdb chain match leaves tmdb_id alone",
			ids:  ProviderIDs{TVDB: "7"},
			want: map[string]any{"tvdb_id": 7},
		},
		{
			name: "tmdb chain match",
			ids:  ProviderIDs{TMDB: "500"},
			want: map[string]any{"tmdb_id": 500},
		},
		{
			name: "omdb match fills only imdb_id",
			ids:  ProviderIDs{IMDB: "tt0111161"},
			want: map[string]any{"imdb_id": "tt0111161"},
		},
		{
			name: "nothing attributed writes no id column",
			ids:  ProviderIDs{},
			want: map[string]any{},
		},
		{
			name: "a non-numeric key never reaches an integer column",
			ids:  ProviderIDs{TMDB: "anilist-9253", TVDB: "tt1"},
			want: map[string]any{},
		},
		{
			name: "sidecar and chain keys land in their own columns",
			ids:  ProviderIDs{TMDB: "123", TVDB: "7", IMDB: "tt1"},
			want: map[string]any{"tmdb_id": 123, "tvdb_id": 7, "imdb_id": "tt1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			update := newMediaUpdate(testMediaUUID)
			update.setProviderIDs(tc.ids)
			got := assignedColumns(t, update)
			if len(got) != len(tc.want) {
				t.Fatalf("assigned columns = %v, want %v", got, tc.want)
			}
			for column, value := range tc.want {
				if got[column] != value {
					t.Errorf("%s = %v, want %v", column, got[column], value)
				}
			}
		})
	}
}

func TestChainReportsResolvingProvider(t *testing.T) {
	tvdbCalls := 0
	tvdbOnly := &MetadataFetcher{
		tvdb: stubTVDBWithPoster(t, &tvdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"tvdb"},
			MatchStrictness:  "normal",
		},
	}
	details, provider, _, err := tvdbOnly.FetchTVMetadata("Gap Show", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if provider != "tvdb" {
		t.Fatalf("provider = %q, want tvdb", provider)
	}
	update := newMediaUpdate(testMediaUUID)
	update.setProviderIDs(details.IDs(provider))
	columns := assignedColumns(t, update)
	if _, ok := columns["tmdb_id"]; ok {
		t.Errorf("a TVDB match must not write tmdb_id, got %v", columns)
	}
	if columns["tvdb_id"] != 7 {
		t.Errorf("tvdb_id = %v, want 7", columns["tvdb_id"])
	}
}

func TestChainKeepsSidecarTMDBIDAcrossATVDBMatch(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><tmdbid>123</tmdbid>")
	tvdbCalls := 0
	f := &MetadataFetcher{
		tvdb: stubTVDBWithPoster(t, &tvdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"local", "tvdb"},
			PreferLocal:      true,
			MatchStrictness:  "normal",
		},
	}
	details, provider, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatal(err)
	}
	if provider != "tvdb" {
		t.Fatalf("provider = %q, want tvdb", provider)
	}
	columns := assignedColumns(t, updateWithIDs(details.IDs(provider)))
	if columns["tmdb_id"] != 123 {
		t.Errorf("tmdb_id = %v, want the sidecar key 123", columns["tmdb_id"])
	}
	if columns["tvdb_id"] != 7 {
		t.Errorf("tvdb_id = %v, want the resolved key 7", columns["tvdb_id"])
	}
}

func TestLocalOnlyMatchStillWritesTMDBID(t *testing.T) {
	showDir := writeTVShowNFOFixture(t,
		"<title>My Curated Show</title><plot>Curated.</plot><tmdbid>123</tmdbid>")
	f := &MetadataFetcher{settings: tvTestSettings()}

	details, provider, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatal(err)
	}
	columns := assignedColumns(t, updateWithIDs(details.IDs(provider)))
	if columns["tmdb_id"] != 123 {
		t.Errorf("tmdb_id = %v, want 123: an NFO id is a TMDB id by construction", columns["tmdb_id"])
	}
}

func TestOMDbMatchLeavesTMDBIDAlone(t *testing.T) {
	omdbCalls := 0
	f := &MetadataFetcher{
		omdb: stubOMDbWithPoster(t, &omdbCalls),
		settings: models.MetadataSettings{
			ProviderPriority: []string{"omdb"},
			MatchStrictness:  "normal",
		},
	}
	details, provider, _, err := f.FetchMovieMetadata("Gap Movie", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if provider != "omdb" {
		t.Fatalf("provider = %q, want omdb", provider)
	}
	columns := assignedColumns(t, updateWithIDs(details.IDs(provider)))
	if _, ok := columns["tmdb_id"]; ok {
		t.Errorf("an OMDb match must not write tmdb_id, got %v", columns)
	}
	if columns["imdb_id"] != "tt1" {
		t.Errorf("imdb_id = %v, want tt1", columns["imdb_id"])
	}
}

func TestMovieNFOWriterAttributesIDs(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "movie.nfo")
	details := &MovieDetails{Title: "Gap Movie", ID: "tt1"}
	if err := writeMovieNFO(nfoPath, details, details.IDs("omdb"), ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	out := readFileString(t, nfoPath)
	if strings.Contains(out, "<tmdbid>") {
		t.Errorf("an OMDb id was written as tmdbid:\n%s", out)
	}
	if !strings.Contains(out, "<imdbid>tt1</imdbid>") {
		t.Errorf("imdbid missing:\n%s", out)
	}
}

func TestTVShowNFOWriterDropsAPoisonedTMDBID(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "tvshow.nfo")
	// TVDB series id parked in tmdbid, which stored rows can still carry
	poisoned := "<?xml version=\"1.0\"?>\n<tvshow><title>Show</title><tmdbid>7</tmdbid></tvshow>"
	if err := os.WriteFile(nfoPath, []byte(poisoned), 0o644); err != nil {
		t.Fatal(err)
	}
	details := &TVDetails{Title: "Show", ID: "7"}
	if err := writeTVShowNFO(nfoPath, details, details.IDs("tvdb"), ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	out := readFileString(t, nfoPath)
	if strings.Contains(out, "<tmdbid>") {
		t.Errorf("the misattributed tmdbid must not survive the rewrite:\n%s", out)
	}
	if !strings.Contains(out, "<tvdbid>7</tvdbid>") {
		t.Errorf("tvdbid missing:\n%s", out)
	}
}

func TestTVShowNFOWriterKeepsAnUnrelatedTMDBID(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "tvshow.nfo")
	existing := "<?xml version=\"1.0\"?>\n<tvshow><title>Show</title><tmdbid>123</tmdbid></tvshow>"
	if err := os.WriteFile(nfoPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	details := &TVDetails{Title: "Show", ID: "7"}
	if err := writeTVShowNFO(nfoPath, details, details.IDs("tvdb"), ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	out := readFileString(t, nfoPath)
	if !strings.Contains(out, "<tmdbid>123</tmdbid>") {
		t.Errorf("a TMDB key the fetch did not learn must survive:\n%s", out)
	}
}

func updateWithIDs(ids ProviderIDs) *mediaUpdate {
	update := newMediaUpdate(testMediaUUID)
	update.setProviderIDs(ids)
	return update
}

// Maps each assigned column to its bound value, without the unconditional updated_at clause
func assignedColumns(t *testing.T, update *mediaUpdate) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, clause := range update.updates {
		column, placeholder, ok := strings.Cut(clause, " = $")
		if !ok {
			continue
		}
		position := 0
		for _, digit := range placeholder {
			position = position*10 + int(digit-'0')
		}
		if position < 1 || position > len(update.args) {
			t.Fatalf("clause %q points outside the %d bound arguments", clause, len(update.args))
		}
		out[column] = update.args[position-1]
	}
	return out
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
