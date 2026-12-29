// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the guards that keep a catalog book from standing in for a numbered episode of a series, and the identities they take back

package metadata

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestAudiobookEpisodeNumbersFromRipFolders(t *testing.T) {
	cases := map[string]int{
		"040 Geister-Schocker - Totengeflüster":           40,
		"011_Die Karten des Blutes":                       11,
		"001 - Der Super-Papagei":                         1,
		"Die drei Fragezeichen - Folge 069 - Späte Rache": 69,
		"101 Dalmatiner":                                  0,
		"Der Hobbit":                                      0,
	}
	for title, want := range cases {
		if got := AudiobookEpisodeNumber(title); got != want {
			t.Errorf("AudiobookEpisodeNumber(%q) = %d, want %d", title, got, want)
		}
	}
}

func TestACatalogBookWithoutSeriesIsNoEpisode(t *testing.T) {
	holmes := []SearchResult{{ID: "B0D1FPZJ5N", Title: "Späte Rache", Artist: "Arthur Conan Doyle"}}
	episode := AlbumQuery{Album: "Die drei Fragezeichen - Folge 069 - Späte Rache", Kind: "audiobook", Series: "Die drei Fragezeichen", SeriesListed: true}
	if _, ok := pickBestAlbum(holmes, episode, "normal"); ok {
		t.Error("a Sherlock Holmes book without series or number must not match episode 69 from a catalog that lists series")
	}
	episode.SeriesListed = false
	if _, ok := pickBestAlbum(holmes, episode, "normal"); !ok {
		t.Error("a catalog without series data, MusicBrainz, keeps the exact title match")
	}

	nill := []SearchResult{{ID: "B01N2WTW3N", Title: "Geister", Artist: "Nathan Hill"}}
	special := AlbumQuery{Album: "Geister-Schocker - Spezial Die Todesspur der Mumie", Kind: "audiobook", Series: "Geister Schocker"}
	if _, ok := pickBestAlbum(nill, special, "normal"); ok {
		t.Error("a book named like the first word of the series must not match an episode of that series")
	}
	mumie := []SearchResult{{ID: "mumie", Title: "Die Todesspur der Mumie"}}
	if _, ok := pickBestAlbum(mumie, special, "normal"); !ok {
		t.Error("the episode title itself still matches without a series")
	}

	hobbit := []SearchResult{{ID: "hobbit", Title: "Der Hobbit"}}
	if _, ok := pickBestAlbum(hobbit, AlbumQuery{Album: "Der Hobbit - Hörspiel", Kind: "audiobook", Series: "Der Herr der Ringe"}, "normal"); !ok {
		t.Error("a rip title that only adds to the catalog title still matches")
	}
}

func TestAudiblePodcastEpisodesAreNoBooks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/catalog/products") {
			_, _ = w.Write([]byte(`{"products":[{"asin":"P1","title":"E291 IT CAT","content_type":"Podcast"},{"asin":"B1","title":"Das blaue Licht","content_type":"Product"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"product":{"asin":"P1","title":"E291 IT CAT","content_type":"Podcast"}}`))
	}))
	t.Cleanup(srv.Close)
	p := &AudibleProvider{client: srv.Client(), baseURL: srv.URL}
	results, err := p.SearchAlbum("", "Das blaue Licht", nil)
	if err != nil || len(results) != 1 || results[0].ID != "B1" {
		t.Errorf("search = %+v, %v, want only the book", results, err)
	}
	if _, err := p.GetAlbumDetails("P1"); !errors.Is(err, ErrStoredIdentityWrong) {
		t.Errorf("details of a podcast = %v, want a wrong stored identity", err)
	}
}

func TestAWrongStoredAudibleBookIsSearchedPastUnderTheFolderTitle(t *testing.T) {
	found := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/catalog/products/B01N2WTW3N"):
			_, _ = w.Write([]byte(`{"product":{"asin":"B01N2WTW3N","title":"Geister","content_type":"Product","authors":[{"name":"Nathan Hill"}]}}`))
		case strings.HasSuffix(r.URL.Path, "/catalog/products/GS40"):
			_, _ = w.Write([]byte(`{"product":{"asin":"GS40","title":"Totengeflüster","content_type":"Product","series":[{"title":"Geister-Schocker","sequence":"40"}],"product_images":{"500":"https://img/gs40.jpg"},"publisher_summary":"Folge 40.","category_ladders":[{"ladder":[{"name":"Horror"}]}]}}`))
		case strings.HasSuffix(r.URL.Path, "/catalog/products") && found && strings.Contains(r.URL.Query().Get("keywords"), "Totengeflüster"):
			_, _ = w.Write([]byte(`{"products":[{"asin":"GS40","title":"Totengeflüster","content_type":"Product","series":[{"title":"Geister-Schocker","sequence":"40"}]}]}`))
		default:
			_, _ = w.Write([]byte(`{"products":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	f := &MetadataFetcher{
		audible:  &AudibleProvider{client: srv.Client(), baseURL: srv.URL},
		settings: models.MetadataSettings{ProviderPriority: []string{"audible"}, MatchStrictness: "normal"},
	}
	q := AlbumQuery{Album: "Geister", LocalAlbum: "040 Geister-Schocker - Totengeflüster", Kind: "audiobook", Series: "Geister Schocker", Number: 40}
	stored := StoredAlbumIDs{"audible": "B01N2WTW3N"}

	details, provider, err := f.FetchAlbumMetadata(q, stored)
	if err != nil || provider != "audible" || details.ID != "GS40" {
		t.Fatalf("fetch = %v %s %v, want the episode found under the folder title", details, provider, err)
	}
	found = false
	if _, _, err := f.FetchAlbumMetadata(q, stored); !errors.Is(err, ErrStoredIdentityWrong) {
		t.Errorf("err = %v, want the wrong stored identity reported when nothing else matches", err)
	}
	if _, _, err := f.FetchAlbumMetadata(AlbumQuery{Album: "Geister", Kind: "audiobook"}, stored); err != nil {
		t.Errorf("a standalone book keeps its stored identity, got %v", err)
	}
}

func TestAnAlbumNFORewriteWithoutMergeLeavesNoOldFields(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "album.nfo")
	old := `<?xml version="1.0" encoding="UTF-8"?>
<album><title>Geister</title><review>Ein Familienroman.</review><narrator>Uve Teschner</narrator><customtag>kept</customtag></album>`
	if err := os.WriteFile(nfoPath, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	details := &AlbumDetails{Title: "Totengeflüster"}
	if err := writeAlbumNFO(nfoPath, details, nil, ArtworkPaths{}, nil, NFOMeta{Mode: IdentityNFO}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Familienroman") || strings.Contains(string(raw), "Uve Teschner") {
		t.Errorf("the rewrite kept fields of the removed identity:\n%s", raw)
	}
	if !strings.Contains(string(raw), "<customtag>kept</customtag>") {
		t.Errorf("the rewrite lost a foreign element:\n%s", raw)
	}
	if err := writeAlbumNFO(nfoPath, &AlbumDetails{Title: "Totengeflüster"}, nil, ArtworkPaths{}, nil, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
}

func TestAudiobookEpisodesTheCatalogPhrasesDifferently(t *testing.T) {
	cases := []struct {
		name      string
		candidate SearchResult
		q         AlbumQuery
		want      bool
	}{
		{"the album artist names the catalog series of a collection folder",
			SearchResult{ID: "heidi", Title: "Heidi I", Series: "Die Originale", SeriesSequence: "68"},
			AlbumQuery{Album: "Heidi I", Artist: "Europa - Die Originale Staffel 6", Kind: "audiobook", Series: "Die 100 schoensten Kinder Hoerspiele - EUROPA", Number: 68, SeriesListed: true}, true},
		{"a hyphen joins what the rip spells apart",
			SearchResult{ID: "mafia", Title: "Die Makler-Mafia", Series: "TKKG", SeriesSequence: "163"},
			AlbumQuery{Album: "TKKG - 163 - Die Makler Mafia", Artist: "TKKG", Kind: "audiobook", Series: "TKKG", Number: 163, SeriesListed: true}, true},
		{"a plus sign joins two plays",
			SearchResult{ID: "wolf", Title: "Peter und der Wolf+Der Nussknacker", Series: "Die Originale", SeriesSequence: "63"},
			AlbumQuery{Album: "Peter und der Wolf + Der Nussknacker", Artist: "Die Originale", Kind: "audiobook", Series: "Die 100 schoensten Kinder Hoerspiele - EUROPA", Number: 63, SeriesListed: true}, true},
		{"a confirmed episode passes on the words of its title",
			SearchResult{ID: "katze", Title: "Die drei ??? und die schwarze Katze [Neuaufnahme]", Series: "Die drei ???", SeriesSequence: "4"},
			AlbumQuery{Album: "Die drei Fragezeichen - Folge 004 - Die schwarze Katze", Artist: "Die drei Fragezeichen", Kind: "audiobook", Series: "Die drei Fragezeichen", Number: 4, SeriesListed: true}, true},
		{"a spin-off series with the same number shares no words",
			SearchResult{ID: "junior", Title: "TKKG Junior: Das Rätsel", Series: "TKKG Junior", SeriesSequence: "5"},
			AlbumQuery{Album: "TKKG - 005 - Das Phantom auf dem Feuerstuhl", Artist: "TKKG", Kind: "audiobook", Series: "TKKG", Number: 5, SeriesListed: true}, false},
		{"shared words do not rescue another episode number",
			SearchResult{ID: "other", Title: "Die drei ??? und die schwarze Katze", Series: "Die drei ???", SeriesSequence: "5"},
			AlbumQuery{Album: "Die drei Fragezeichen - Folge 004 - Die schwarze Katze", Kind: "audiobook", Series: "Die drei Fragezeichen", Number: 4, SeriesListed: true}, false},
		{"a series that agrees with neither the folder nor the artist stays out",
			SearchResult{ID: "grusel", Title: "Heidi I", Series: "Gruselserie", SeriesSequence: "68"},
			AlbumQuery{Album: "Heidi I", Artist: "Die Originale", Kind: "audiobook", Series: "Die 100 schoensten Kinder Hoerspiele - EUROPA", Number: 68, SeriesListed: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			best, ok := pickBestAlbum([]SearchResult{tc.candidate}, tc.q, "normal")
			if ok != tc.want || (ok && best.ID != tc.candidate.ID) {
				t.Errorf("pick = (%q, %v), want match %v", best.ID, ok, tc.want)
			}
		})
	}
}
