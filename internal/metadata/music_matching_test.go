// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for album title variants, compilation-credit detection and the variant-aware album scoring

package metadata

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
)

func containsFold(list []string, want string) bool {
	return slices.Contains(list, want)
}

func TestAlbumTitleVariants(t *testing.T) {
	cases := map[string]string{
		"Future Trance Vol. 16":                            "Future Trance 16",
		"Future Trance Vol. 04":                            "Future Trance 4",
		"Best Of 1980-1990 - Vol. 08":                      "Best Of 1980-1990 - 8",
		"Future Trance Vol.60":                             "Future Trance 60",
		"Bravo Hits Vol 100":                               "Bravo Hits 100",
		"Hardbass Chapter 25 WEB":                          "Hardbass Chapter 25",
		"VA - Dream Dance Vol. 9":                          "Dream Dance 9",
		"Future Trance Vol. 63 (Special Edition)":          "Future Trance 63",
		"Befehl Von Ganz Unten CD":                         "Befehl Von Ganz Unten",
		"Guten Tag CD1":                                    "Guten Tag",
		"Friends (1968) [FLAC] {Japan Pastmasters}":        "Friends (1968)",
		"CELEBRATION [1994]":                               "CELEBRATION",
		"Ceremonials (Deluxe Edition)":                     "Ceremonials",
		"Monument Remastered Deluxe Edition Disk 2 Disc 2": "Monument",
	}
	for title, want := range cases {
		got := AlbumTitleVariants(title)
		if got[0] != title {
			t.Errorf("%q: first variant must be the original, got %q", title, got[0])
		}
		if !containsFold(got, want) {
			t.Errorf("%q: variants %q miss %q", title, got, want)
		}
	}
	if got := AlbumTitleVariants("One X"); len(got) != 1 {
		t.Errorf("clean title should produce no extra variants, got %q", got)
	}
}

func TestIsVariousArtists(t *testing.T) {
	for _, name := range []string{
		"Various Artists", "various", "VA", "V.A.", "_Various Artists",
		"Verschiedene Interpreten", "Verschiedenes", "Sampler",
		"200 Degee, A, Acidphase III, Atlantic Ocean, B.B.E.",
	} {
		if !IsVariousArtists(name) {
			t.Errorf("%q should count as Various Artists", name)
		}
	}
	for _, name := range []string{"", "ATB", "sash! feat. la trec", "Simon & Garfunkel", "Kollegah Und Farid Bang"} {
		if IsVariousArtists(name) {
			t.Errorf("%q should not count as Various Artists", name)
		}
	}
}

func TestAudiobookTitleVariants(t *testing.T) {
	got := AudiobookTitleVariants("001 - Der Super-Papagei", "Die drei Fragezeichen")
	for _, want := range []string{"Der Super-Papagei", "Die drei Fragezeichen Der Super-Papagei"} {
		if !containsFold(got, want) {
			t.Errorf("variants %q miss %q", got, want)
		}
	}
	got = AudiobookTitleVariants("015/und der rasende Loewe", "Die Drei ???")
	if !containsFold(got, "und der rasende Loewe") {
		t.Errorf("slash numbering not stripped: %q", got)
	}
	got = AudiobookTitleVariants("Folge 12: Nachts, wenn der Feuerteufel kommt", "")
	if !containsFold(got, "Nachts, wenn der Feuerteufel kommt") {
		t.Errorf("Folge prefix not stripped: %q", got)
	}
}

func TestPickBestAlbumAudiobook(t *testing.T) {
	results := []SearchResult{
		{ID: "other", Title: "Die drei ??? und der Phantomsee", Artist: "H.G. Francis"},
		{ID: "papagei", Title: "Die drei ??? und der Super-Papagei", Artist: "H.G. Francis"},
	}
	// The row's album_artist carries the series label, not the catalog author, and the artist filter must not veto the hit
	q := AlbumQuery{Artist: "Die drei Fragezeichen", Album: "001 - Der Super-Papagei", Kind: "audiobook", Series: "Die drei Fragezeichen"}
	best, ok := pickBestAlbum(results, q, "normal")
	if !ok || best.ID != "papagei" {
		t.Errorf("audiobook should match by title despite author mismatch: got %+v ok=%v", best, ok)
	}
}

func TestPickBestAlbumAudiobookSeriesGuard(t *testing.T) {
	// Same-sounding short titles from entirely different series must never match a TKKG episode
	q := AlbumQuery{Album: "005/Das Phantom auf dem Feuerstuhl", Kind: "audiobook", Series: "TKKG"}
	wrong := []SearchResult{
		{ID: "rost", Title: "Das Phantom", Series: "Ritter Rost", SeriesSequence: "15"},
		{ID: "drei", Title: "und das leere Grab", Series: "Die drei ???", SeriesSequence: "78"},
	}
	if _, ok := pickBestAlbum(wrong, q, "normal"); ok {
		t.Errorf("cross-series candidates must be rejected")
	}

	// The correct episode passes both guards, the series overlaps and the sequence agrees with the leading rip number
	right := []SearchResult{
		{ID: "tkkg5", Title: "Das Phantom auf dem Feuerstuhl", Series: "TKKG Retro-Archiv 1", SeriesSequence: "5"},
		{ID: "tkkg9", Title: "Abenteuer im Ferienlager", Series: "TKKG Retro-Archiv 1", SeriesSequence: "9"},
	}
	best, ok := pickBestAlbum(right, q, "normal")
	if !ok || best.ID != "tkkg5" {
		t.Errorf("agreeing series+sequence should match: got %+v ok=%v", best, ok)
	}

	// Same series but a different episode number is rejected even when the title would score
	if _, ok := pickBestAlbum([]SearchResult{
		{ID: "tkkg9", Title: "Das Phantom auf dem Feuerstuhl", Series: "TKKG", SeriesSequence: "9"},
	}, q, "normal"); ok {
		t.Errorf("sequence disagreement must be rejected")
	}
}

func TestAlbumSequenceNumber(t *testing.T) {
	cases := map[string]float64{"1": 1, "1.5": 1.5, "108": 108, "1-3": 0, "": 0, "abc": 0}
	for sequence, want := range cases {
		if got := AlbumSequenceNumber(sequence); got != want {
			t.Errorf("%q: got %v, want %v", sequence, got, want)
		}
	}
}

func TestPickBestAlbumNumberFromQuery(t *testing.T) {
	// With clean catalog titles the rip number lives in AlbumQuery.Number, and the sequence guard must still reject mismatches
	q := AlbumQuery{Album: "Das Phantom auf dem Feuerstuhl", Kind: "audiobook", Series: "TKKG", Number: 5}
	if _, ok := pickBestAlbum([]SearchResult{
		{ID: "wrong", Title: "Das Phantom auf dem Feuerstuhl", Series: "TKKG", SeriesSequence: "9"},
	}, q, "normal"); ok {
		t.Errorf("sequence disagreement with q.Number must be rejected")
	}
	best, ok := pickBestAlbum([]SearchResult{
		{ID: "right", Title: "Das Phantom auf dem Feuerstuhl", Series: "TKKG", SeriesSequence: "5"},
	}, q, "normal")
	if !ok || best.ID != "right" {
		t.Errorf("agreeing sequence should match: got %+v ok=%v", best, ok)
	}
}

func TestAudiobookEpisodeNumber(t *testing.T) {
	cases := map[string]int{
		"003/Das leere Grab im Moor":     3,
		"174 - Doppelgänger":             174,
		"Folge 12: Nachts":               12,
		"Die drei ??? Folge 78 und mehr": 78,
		"Der Hobbit":                     0,
	}
	for title, want := range cases {
		if got := AudiobookEpisodeNumber(title); got != want {
			t.Errorf("%q: got %d, want %d", title, got, want)
		}
	}
}

func TestAudiobookProviderOrder(t *testing.T) {
	order := func(priority ...string) []string {
		return NewMetadataFetcher(models.MetadataSettings{ProviderPriority: priority}).audiobookProviderOrder()
	}
	same := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	// MusicBrainz is the strict last resort, so it trails the catalogs even when listed ahead of them
	if got := order("local", "musicbrainz", "audible", "storytel"); !same(got, []string{"audible", "storytel", "musicbrainz"}) {
		t.Errorf("order = %v, want the catalogs first and MusicBrainz last", got)
	}
	// Deliberately disabled providers stay disabled and nothing is appended
	if got := order("local", "storytel"); !same(got, []string{"storytel"}) {
		t.Errorf("order = %v, want only storytel", got)
	}
	// Lists without any album provider name none, so the fetch is skipped
	if got := order("local", "tmdb"); len(got) != 0 {
		t.Errorf("order = %v, want nothing", got)
	}
}

func TestPickBestAlbumCompilation(t *testing.T) {
	year2001 := 2001
	release := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	results := []SearchResult{
		{ID: "other", Title: "Trance 2001", Artist: "Various Artists", ReleaseDate: &release},
		{ID: "ft16", Title: "Future Trance 16", Artist: "Various Artists", ReleaseDate: &release},
	}
	// album_artist carries a leaked track artist and the provider spells the title without the volume token
	q := AlbumQuery{Artist: "ATB", Album: "Future Trance Vol. 16", Year: &year2001}
	best, ok := pickBestAlbum(results, q, "normal")
	if !ok || best.ID != "ft16" {
		t.Errorf("compilation should match despite artist/title spelling: got %+v ok=%v", best, ok)
	}

	// Clearly different single artists must still be rejected
	solo := []SearchResult{{ID: "x", Title: "Future Trance 16", Artist: "Some Other Band", ReleaseDate: &release}}
	if _, ok := pickBestAlbum(solo, q, "normal"); ok {
		t.Errorf("a different band's album must not match")
	}
}

func TestBookSeriesKey(t *testing.T) {
	same := [][2]string{
		{"Der Herr der Ringe", "Herr der Ringe"},
		{"Geister Schocker", "Geister-Schocker"},
		{"Die drei Fragezeichen", "drei fragezeichen"},
		{"Kaenguru-Chroniken", "Känguru-Chroniken"},
		{"TKKG", "tkkg"},
	}
	for _, pair := range same {
		if BookSeriesKey(pair[0]) != BookSeriesKey(pair[1]) {
			t.Errorf("%q and %q should key equal (%q vs %q)", pair[0], pair[1], BookSeriesKey(pair[0]), BookSeriesKey(pair[1]))
		}
	}
	different := [][2]string{
		{"TKKG", "TKKG Retro-Archiv"},
		{"Die drei Fragezeichen", "Die drei Fragezeichen Kids"},
		{"Globi", "Papa Moll"},
	}
	for _, pair := range different {
		if BookSeriesKey(pair[0]) == BookSeriesKey(pair[1]) {
			t.Errorf("%q and %q must not key equal", pair[0], pair[1])
		}
	}
	// Bare articles stay themselves instead of collapsing to nothing
	if BookSeriesKey("Die") == "" {
		t.Error("single-word article name must keep a key")
	}
}

func TestIsPlaceholderAuthor(t *testing.T) {
	for _, name := range []string{"N.N.", "n. n.", "Unbekannt", "unknown", "Anonym"} {
		if !IsPlaceholderAuthor(name) {
			t.Errorf("%q should be a placeholder", name)
		}
	}
	for _, name := range []string{"Wolfgang Hohlbein", "J.R.R. Tolkien", ""} {
		if IsPlaceholderAuthor(name) {
			t.Errorf("%q must not be a placeholder", name)
		}
	}
}

func TestAudibleJoinNamesDropsPlaceholders(t *testing.T) {
	got := audibleJoinNames([]audibleName{{Name: "N.N."}, {Name: "J.R.R. Tolkien"}})
	if got != "J.R.R. Tolkien" {
		t.Errorf("placeholder must be dropped from the credit: got %q", got)
	}
	if audibleJoinNames([]audibleName{{Name: "N.N."}}) != "" {
		t.Error("an all-placeholder credit must join to empty")
	}
}

func TestPickBestAlbumRejectsABuriedTitleWithoutAYear(t *testing.T) {
	// Release groups that merely contain the wanted title in the middle score as substrings, and nothing else can vouch for them
	results := []SearchResult{{ID: "mb1", Title: "Grusel Sammlung Die Sumpfhexe und andere Geschichten", Artist: ""}}
	q := AlbumQuery{Album: "Die Sumpfhexe", Kind: "audiobook"}
	for _, strictness := range []string{"strict", "normal"} {
		if _, ok := pickBestAlbum(results, q, strictness); ok {
			t.Errorf("%s scoring must reject a buried title without a year", strictness)
		}
	}
	if _, ok := pickBestAlbum(results, q, "lenient"); !ok {
		t.Error("lenient scoring is the user's choice to keep the buried title")
	}
	year := 2004
	release := time.Date(2004, 1, 1, 0, 0, 0, 0, time.UTC)
	dated := []SearchResult{{ID: "mb1", Title: "Grusel Sammlung Die Sumpfhexe und andere Geschichten", ReleaseDate: &release}}
	if _, ok := pickBestAlbum(dated, AlbumQuery{Album: "Die Sumpfhexe", Kind: "audiobook", Year: &year}, "normal"); !ok {
		t.Error("a matching year still vouches for a buried title under normal scoring")
	}
}

func TestPickBestAlbumCompilationCreditIsAFallbackUnderAnExactTitle(t *testing.T) {
	q := AlbumQuery{Artist: "Sirenia", Album: "1977"}
	sampler := []SearchResult{{ID: "hits", Title: "1977 Hits", Artist: "Various Artists"}}
	if _, ok := pickBestAlbum(sampler, q, "normal"); ok {
		t.Error("a compilation with a longer title is no match for a named artist")
	}
	exact := []SearchResult{{ID: "va", Title: "1977", Artist: "Various Artists"}}
	if best, ok := pickBestAlbum(exact, q, "normal"); !ok || best.ID != "va" {
		t.Errorf("an exactly titled compilation is the fallback for a leaked performer credit, got (%q, %v)", best.ID, ok)
	}
}

func TestAlbumArtistSpellings(t *testing.T) {
	cases := []struct {
		credit string
		want   []string
	}{
		{"Bon Jovi, Jon Bon Jovi", []string{"Bon Jovi", "Jon Bon Jovi"}},
		{"Aerosmith, Aerosmith (Duet with Carrie Underwood)", []string{"Aerosmith"}},
		{"Sia feat. Sean Paul", []string{"Sia"}},
		{"Rammstein", nil},
	}
	for _, tc := range cases {
		if got := albumArtistSpellings(tc.credit); strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%q = %v, want %v", tc.credit, got, tc.want)
		}
	}
}

func TestAlbumSearchVariantsGoBeyondTheScoredOnes(t *testing.T) {
	got := albumSearchVariants(AlbumQuery{Artist: "Aerosmith", Album: "Pump (HDTracks)"})
	if got[len(got)-1] != "Pump" {
		t.Errorf("variants %v must end with every parenthetical removed", got)
	}
	if got := albumSearchVariants(AlbumQuery{Artist: "Aerosmith", Album: "Aerosmith - Pump"}); !containsFold(got, "Pump") {
		t.Errorf("variants %v miss the title without its artist prefix", got)
	}
	if got := albumSearchVariants(AlbumQuery{Artist: "Foo", Album: "Aerosmith - Pump"}); containsFold(got, "Pump") {
		t.Errorf("variants %v drop a prefix that is not the album artist", got)
	}
	if containsFold(AlbumTitleVariants("Thriller (Live)"), "Thriller") {
		t.Error("the scored spellings must keep a version marker, or a live record would score like the album")
	}
}

func TestPickBestAlbumRejectsABuriedMusicTitleWithAYear(t *testing.T) {
	year := 1997
	release := time.Date(1997, 1, 1, 0, 0, 0, 0, time.UTC)
	listing := []SearchResult{
		{ID: "greatest", Title: "Greatest Hits 1973-1988", Artist: "Aerosmith", ReleaseDate: &release},
		{ID: "nine", Title: "Nine Lives", Artist: "Aerosmith", ReleaseDate: &release},
	}
	if best, ok := pickBestAlbum(listing, AlbumQuery{Artist: "Aerosmith", Album: "Hits", Year: &year}, "normal"); ok {
		t.Errorf("picked %q, want no match for a title buried in another album of the listing", best.ID)
	}
	if best, ok := pickBestAlbum(listing, AlbumQuery{Artist: "Aerosmith", Album: "Greatest Hits", Year: &year}, "normal"); !ok || best.ID != "greatest" {
		t.Errorf("pick = (%q, %v), want the album the query title starts", best.ID, ok)
	}
}

func TestNamesOverlapComparesWholeTokens(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"a short name inside a longer word is not the same act", "Bach", "Bachman Turner Overdrive", false},
		{"a leading article does not separate the names", "Beatles", "The Beatles", true},
		{"a featured credit keeps the main act", "Daft Punk", "Daft Punk feat. Pharrell Williams", true},
		{"punctuation inside a name does not matter", "AC/DC", "ACDC", true},
		{"a hyphen and a space split the same way", "Bachman-Turner Overdrive", "Bachman Turner Overdrive", true},
		{"a partial token overlap is not enough", "Turner Overdrive Band", "Bachman Turner Overdrive", false},
		{"an empty name never agrees", "", "Bach", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := namesOverlap(tc.a, tc.b); got != tc.want {
				t.Errorf("namesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if got := namesOverlap(tc.b, tc.a); got != tc.want {
				t.Errorf("namesOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
			}
		})
	}
}
