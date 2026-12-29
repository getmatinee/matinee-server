// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the album rules the gap fill, release types, catalog language, TheAudioDB listing fallback, credit ladder and new identity keep

package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestFillAlbumDetailsMergesTheBookFacts(t *testing.T) {
	acc := &AlbumDetails{ID: "mb", Title: "Der Super-Papagei"}
	next := &AlbumDetails{ID: "asin", Title: "Folge 1: Der Super-Papagei", Series: "Die drei ???", SeriesSequence: "1", Narrator: "Oliver Rohrbeck"}
	merged := fillAlbumDetails(acc, next)
	if merged.Series != "Die drei ???" || merged.SeriesSequence != "1" || merged.Narrator != "Oliver Rohrbeck" {
		t.Errorf("merged = %+v, want the series, its number and the narrator from the later provider", merged)
	}
	if merged.ID != "mb" || merged.Title != "Der Super-Papagei" {
		t.Errorf("merged = %+v, want the identity kept", merged)
	}
}

// Lists two same-titled episodes of a series, the lower one first, and serves either as a product
func stubAudibleEpisodes(t *testing.T) *AudibleProvider {
	t.Helper()
	product := func(asin, title, sequence string) string {
		return `{"asin":"` + asin + `","title":"` + title + `","authors":[{"name":"Stefan Wolf"}],"narrators":[{"name":"Sascha Draeger"}],` +
			`"series":[{"title":"TKKG","sequence":"` + sequence + `"}],"product_images":{"500":"https://img/` + asin + `.jpg"},` +
			`"publisher_summary":"Ein Fall.","category_ladders":[{"ladder":[{"name":"Kinder"}]}]}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/catalog/products"):
			_, _ = w.Write([]byte(`{"products":[` + product("A5", "Abenteuer im Kaiserpalast", "5") + `,` +
				product("A9", "Abenteuer im Kaiserpalast", "9") + `]}`))
		case strings.HasSuffix(r.URL.Path, "/catalog/products/A9"):
			_, _ = w.Write([]byte(`{"product":` + product("A9", "Abenteuer im Kaiserpalast", "9") + `}`))
		case strings.HasSuffix(r.URL.Path, "/catalog/products/A5"):
			_, _ = w.Write([]byte(`{"product":` + product("A5", "Abenteuer im Kaiserpalast", "5") + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &AudibleProvider{client: srv.Client(), baseURL: srv.URL}
}

// Sends every request, the Cover Art Archive lookup included, to the stub server
type stubHost struct {
	target string
	base   http.RoundTripper
}

func (h stubHost) RoundTrip(r *http.Request) (*http.Response, error) {
	target, err := url.Parse(h.target)
	if err != nil {
		return nil, err
	}
	r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
	return h.base.RoundTrip(r)
}

// Knows one release group without cover art
func stubMusicBrainzReleaseGroup(t *testing.T, id, title string) *MusicBrainzProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/release-group/"+id) && r.URL.Query().Get("fmt") == "json" {
			_, _ = w.Write([]byte(`{"id":"` + id + `","title":"` + title + `","artist-credit":[{"name":"Stefan Wolf"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Transport = stubHost{target: srv.URL, base: client.Transport}
	return &MusicBrainzProvider{client: client, baseURL: srv.URL}
}

func TestAlbumGapFillKeepsTheEpisodeNumberAndTheBookFacts(t *testing.T) {
	f := &MetadataFetcher{
		musicbrainz: stubMusicBrainzReleaseGroup(t, "rg-9", "Abenteuer im Kaiserpalast"),
		audible:     stubAudibleEpisodes(t),
		settings:    models.MetadataSettings{ProviderPriority: []string{"audible", "musicbrainz"}, MatchStrictness: "normal"},
	}
	q := AlbumQuery{Artist: "TKKG", Album: "009 - Abenteuer im Kaiserpalast", Kind: "audiobook", Series: "TKKG", Number: 9}
	details, provider, err := f.FetchAlbumMetadata(q, StoredAlbumIDs{"musicbrainz": "rg-9"})
	if err != nil {
		t.Fatal(err)
	}
	if provider != "musicbrainz" || details.ID != "rg-9" {
		t.Fatalf("identity = %s %s, want the stored MusicBrainz release group", provider, details.ID)
	}
	if details.Series != "TKKG" || details.SeriesSequence != "9" || details.Narrator != "Sascha Draeger" {
		t.Errorf("details = %+v, want episode 9's series facts filled from Audible, not episode 5's", details)
	}
	if details.PosterURL == nil || !strings.Contains(*details.PosterURL, "A9") {
		t.Errorf("cover = %v, want episode 9's", details.PosterURL)
	}
}

func TestPickBestAlbumRanksTheAlbumAboveItsSingle(t *testing.T) {
	results := []SearchResult{
		{ID: "single", Title: "Thriller", Artist: "Michael Jackson", ReleaseTypes: []string{"single"}},
		{ID: "live", Title: "Thriller", Artist: "Michael Jackson", ReleaseTypes: []string{"album", "live"}},
		{ID: "album", Title: "Thriller", Artist: "Michael Jackson", ReleaseTypes: []string{"album"}},
	}
	best, ok := pickBestAlbum(results, AlbumQuery{Artist: "Michael Jackson", Album: "Thriller"}, "normal")
	if !ok || best.ID != "album" {
		t.Errorf("pick = (%q, %v), want the plain album over the single and the live record", best.ID, ok)
	}
	best, ok = pickBestAlbum(results, AlbumQuery{Artist: "Michael Jackson", Album: "Thriller Live"}, "normal")
	if !ok || best.ID != "live" {
		t.Errorf("pick = (%q, %v), want the live record once the query asks for it", best.ID, ok)
	}
	untyped := []SearchResult{{ID: "d1", Title: "Thriller", Artist: "Michael Jackson"}}
	if best, ok := pickBestAlbum(untyped, AlbumQuery{Artist: "Michael Jackson", Album: "Thriller"}, "normal"); !ok || best.ID != "d1" {
		t.Errorf("pick = (%q, %v), want a provider without types unaffected", best.ID, ok)
	}
}

func TestAudioDBAlbumTextFollowsTheProviderLanguage(t *testing.T) {
	album := audioDBAlbum{StrDescriptionEN: "English.", StrDescriptionDE: "Deutsch."}
	if got := album.description("de-CH"); got != "Deutsch." {
		t.Errorf("de-CH description = %q, want the German text", got)
	}
	if got := album.description("fr"); got != "English." {
		t.Errorf("fr description = %q, want the English fallback", got)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"album":[{"idAlbum":"1","strAlbum":"Thriller","strArtist":"Thriller"}]}`))
	}))
	t.Cleanup(srv.Close)
	p := &AudioDBProvider{client: srv.Client(), baseURL: srv.URL, Language: "de"}
	results, err := p.SearchAlbum("", "Thriller", nil)
	if err != nil || len(results) != 0 || calls != 0 {
		t.Errorf("search without an artist = %d results, %d calls, %v, want nothing asked", len(results), calls, err)
	}
}

func TestANewIdentityReplacesEveryAlbumID(t *testing.T) {
	db := dbtest.Open(t)
	mediaID := uuid.New()
	release := time.Date(2001, 5, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO media (id, title, media_type, musicbrainz_id, audible_asin, release_date) VALUES ($1, 'Old', 'audiobook', 'rg-old', 'A-old', '1999-01-01')`, mediaID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, mediaID, "books/"+mediaID.String()+"/01.mp3"); err != nil {
		t.Fatal(err)
	}
	ctx := ApplyContext{Context: context.Background(), DB: db, NewIdentity: true}
	if err := ctx.ApplyAlbumDetails(mediaID, "/media/books/x/01.mp3", &AlbumDetails{ID: "S-new", Title: "New", ReleaseDate: &release}, "storytel", true); err != nil {
		t.Fatal(err)
	}
	ids, err := LoadStoredAlbumIDs(db, mediaID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids["storytel"] != "S-new" {
		t.Errorf("ids after identify = %v, want only the Storytel id", ids)
	}
	var year int
	if err := db.QueryRow(`SELECT CAST(strftime('%Y', release_date) AS INTEGER) FROM media WHERE id = $1`, mediaID).Scan(&year); err == nil && year != 2001 {
		t.Errorf("release year after identify = %d, want the catalog's 2001", year)
	}
}

// Title search knows nothing, the artist listing holds two albums, and every request is recorded as "artist|album"
func stubAudioDBListing(t *testing.T, asked *[]string) *AudioDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		artist, album := r.URL.Query().Get("s"), r.URL.Query().Get("a")
		*asked = append(*asked, artist+"|"+album)
		switch {
		case strings.HasSuffix(r.URL.Path, "/album.php"):
			_, _ = w.Write([]byte(`{"album":[{"idAlbum":"1","strAlbum":"Cosmo's Factory","strArtist":"Creedence Clearwater Revival","intYearReleased":"1970","strGenre":"Rock","strAlbumThumb":"https://img/1.jpg"}]}`))
		case album != "" || artist != "Creedence Clearwater Revival":
			_, _ = w.Write([]byte(`{"album":null}`))
		default:
			_, _ = w.Write([]byte(`{"album":[{"idAlbum":"1","strAlbum":"Cosmo's Factory","strArtist":"Creedence Clearwater Revival","intYearReleased":"1970"},` +
				`{"idAlbum":"2","strAlbum":"Pendulum","strArtist":"Creedence Clearwater Revival","intYearReleased":"1970"}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	audioDBDiscographyMemo.put("", "", nil)
	return &AudioDBProvider{client: srv.Client(), baseURL: srv.URL}
}

func TestAudioDBSearchFallsBackToTheArtistListing(t *testing.T) {
	var asked []string
	p := stubAudioDBListing(t, &asked)
	results, err := p.SearchAlbum("Creedence Clearwater Revival", "Cosmos Factory", nil)
	if err != nil || len(results) != 2 {
		t.Fatalf("results = %d, %v, want the two listed albums", len(results), err)
	}
	if len(asked) != 2 || asked[1] != "Creedence Clearwater Revival|" {
		t.Fatalf("asked %v, want the title search and then the listing", asked)
	}
	if _, err := p.SearchAlbum("Creedence Clearwater Revival", "Pendulum Deluxe", nil); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 3 {
		t.Errorf("asked %v, want the listing served from memory for the second album", asked)
	}
	if _, err := p.SearchAlbum("Various Artists", "Bravo Hits", nil); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 4 || asked[3] != "Various Artists|Bravo Hits" {
		t.Errorf("asked %v, want no listing for a compilation credit", asked)
	}
}

func TestFetchAlbumMetadataMatchesTheCatalogSpelling(t *testing.T) {
	var asked []string
	f := &MetadataFetcher{
		audiodb:  stubAudioDBListing(t, &asked),
		settings: models.MetadataSettings{ProviderPriority: []string{"audiodb"}, MatchStrictness: "normal"},
	}
	details, provider, err := f.FetchAlbumMetadata(AlbumQuery{Artist: "Creedence Clearwater Revival", Album: "Cosmos Factory", Kind: "music"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if provider != "audiodb" || details.ID != "1" || details.Title != "Cosmo's Factory" {
		t.Errorf("match = %s %s %q, want the catalog's Cosmo's Factory", provider, details.ID, details.Title)
	}
}

func TestFetchAlbumMetadataTriesEachNameOfAJoinedCredit(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("s"))
		if strings.HasSuffix(r.URL.Path, "/album.php") || r.URL.Query().Get("s") == "Bon Jovi" {
			_, _ = w.Write([]byte(`{"album":[{"idAlbum":"7","strAlbum":"Crush","strArtist":"Bon Jovi","intYearReleased":"2000","strGenre":"Rock","strAlbumThumb":"https://img/7.jpg"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"album":null}`))
	}))
	t.Cleanup(srv.Close)
	audioDBDiscographyMemo.put("", "", nil)
	f := &MetadataFetcher{
		audiodb:  &AudioDBProvider{client: srv.Client(), baseURL: srv.URL},
		settings: models.MetadataSettings{ProviderPriority: []string{"audiodb"}, MatchStrictness: "normal"},
	}
	details, _, err := f.FetchAlbumMetadata(AlbumQuery{Artist: "Bon Jovi, Jon Bon Jovi", Album: "Crush", Kind: "music"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if details.ID != "7" {
		t.Fatalf("match = %q, want the album found under the first name", details.ID)
	}
	if asked[0] != "Bon Jovi, Jon Bon Jovi" {
		t.Errorf("first ask = %q, want the full credit", asked[0])
	}
	for _, name := range asked {
		if name == "Jon Bon Jovi" {
			t.Error("the second name was asked although the first one matched")
		}
	}
	if !strings.Contains(strings.Join(asked, ","), "Bon Jovi,") {
		t.Errorf("asked %v, want the single name Bon Jovi", asked)
	}
}

func TestAlbumSearchLeftByABusyProviderIsNotANoMatch(t *testing.T) {
	audible := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"products":[]}`))
	}))
	t.Cleanup(audible.Close)
	busy := true
	musicbrainz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if busy {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"release-groups":[]}`))
	}))
	t.Cleanup(musicbrainz.Close)
	resetPause := func() {
		musicBrainzThrottle.mu.Lock()
		musicBrainzThrottle.busyUntil = time.Time{}
		musicBrainzThrottle.mu.Unlock()
	}
	t.Cleanup(resetPause)
	f := &MetadataFetcher{
		audible:     &AudibleProvider{client: audible.Client(), baseURL: audible.URL},
		musicbrainz: &MusicBrainzProvider{client: musicbrainz.Client(), baseURL: musicbrainz.URL},
		settings:    models.MetadataSettings{ProviderPriority: []string{"audible", "musicbrainz"}, MatchStrictness: "normal"},
	}
	q := AlbumQuery{Artist: "Wilhelm Hauff", Album: "Der kleine Muck", Kind: "audiobook"}

	if _, _, err := f.FetchAlbumMetadata(q, nil); !errors.Is(err, ErrProviderBusy) {
		t.Errorf("err = %v, want the busy MusicBrainz error rather than a missing match", err)
	}

	resetPause()
	busy = false
	_, _, err := f.FetchAlbumMetadata(q, nil)
	if err == nil || errors.Is(err, ErrProviderBusy) || !strings.Contains(err.Error(), "no metadata found") {
		t.Errorf("err = %v, want the plain no-match error when every provider answered", err)
	}
}
