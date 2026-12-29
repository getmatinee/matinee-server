// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the A-Z letter index against the title listing, leading articles and a malformed library filter

package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (f *authzFixture) seedTitledMovie(t *testing.T, libraryID uuid.UUID, title string) {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, "movie")
	f.exec(`UPDATE media SET title = $2 WHERE id = $1`, mediaID, title)
}

func (f *authzFixture) letterIndex(t *testing.T, query string) []letterIndexEntry {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/media/letters?"+query, "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/media/letters?%s answered %d: %s", query, recorder.Code, recorder.Body.String())
	}
	var body struct {
		Letters []letterIndexEntry `json:"letters"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode letters: %v", err)
	}
	return body.Letters
}

func TestMediaLettersFollowTheTitleOrdering(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	for _, title := range []string{"The Matrix", "Alien", "2001", "Zorro", "Aliens", "An American Werewolf in London"} {
		f.seedTitledMovie(t, libraryID, title)
	}
	scope := "library_id=" + libraryID.String() + "&type=movie"

	cases := []struct {
		name  string
		query string
		want  []letterIndexEntry
	}{
		{"ascending puts the digit bucket first and skips articles", scope + "&sort=title&order=asc",
			[]letterIndexEntry{{"#", 0}, {"A", 1}, {"M", 4}, {"Z", 5}}},
		{"descending walks the same buckets backwards", scope + "&sort=title&order=desc",
			[]letterIndexEntry{{"Z", 0}, {"M", 1}, {"A", 2}, {"#", 5}}},
		{"a non-title sort has no letters", scope + "&sort=created_at", []letterIndexEntry{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := f.letterIndex(t, tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("letters = %+v, want %+v", got, tc.want)
			}
		})
	}

	// The positions only mean something against the listing they index into
	want := []string{"2001", "Alien", "Aliens", "An American Werewolf in London", "The Matrix", "Zorro"}
	if got := f.listedTitles(t, "/api/media?"+scope+"&sort=title&order=asc&limit=50"); !reflect.DeepEqual(got, want) {
		t.Errorf("listing order is %v, want %v", got, want)
	}
}

func TestMalformedLibraryFilterIsRefused(t *testing.T) {
	f := newAuthzFixture(t)
	for _, path := range []string{"/api/media?library_id=nope", "/api/music/artists?library_id=nope", "/api/media/letters?library_id=nope&sort=title"} {
		recorder := f.do(t, http.MethodGet, path, "", f.adminToken, false)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s answered %d, want 400: %s", path, recorder.Code, recorder.Body.String())
		}
	}
}

func (f *authzFixture) seedTitledSeries(t *testing.T, libraryID uuid.UUID, title string, hasSeriesRow bool) {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, "tv_series")
	f.exec(`UPDATE media SET title = $2 WHERE id = $1`, mediaID, title)
	if hasSeriesRow {
		f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, uuid.New(), mediaID)
	}
}

// Kept apart from the server expression so a change to one of them fails instead of agreeing
var clientArticleRe = regexp.MustCompile(`(?i)^((the|a|an|der|die|das|ein|eine|le|la|les|un|une|des|il|lo|gli|el|los|las|uno|una|unos|unas)\s+|(l|un)'\s*)`)

func clientSortLetter(title string) string {
	trimmed := strings.TrimSpace(title)
	stripped := strings.TrimSpace(clientArticleRe.ReplaceAllString(trimmed, ""))
	if stripped == "" {
		stripped = trimmed
	}
	runes := []rune(strings.ToUpper(stripped))
	if len(runes) > 0 && runes[0] >= 'A' && runes[0] <= 'Z' {
		return string(runes[0])
	}
	return "#"
}

// What the server index has to reproduce without loading the whole listing
func clientLetterIndex(titles []string) []letterIndexEntry {
	entries := []letterIndexEntry{}
	seen := map[string]bool{}
	for index, title := range titles {
		letter := clientSortLetter(title)
		if seen[letter] {
			continue
		}
		seen[letter] = true
		entries = append(entries, letterIndexEntry{Letter: letter, Index: index})
	}
	return entries
}

func TestLibraryLettersIndexTheUntypedListing(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	for _, title := range []string{"The Matrix", "Alien", "2001", "Zorro", "#Nine", "L'"} {
		f.seedTitledMovie(t, libraryID, title)
	}
	// The library page pages through /media with a library filter and no type, which is the query its letters carry
	scope := "library_id=" + libraryID.String() + "&sort=title&order=asc"

	titles := f.listedTitles(t, "/api/media?"+scope+"&limit=50")
	want := clientLetterIndex(titles)
	if got := f.letterIndex(t, scope); !reflect.DeepEqual(got, want) {
		t.Errorf("letters = %+v, want %+v for %v", got, want, titles)
	}
}

func TestSeriesLettersIndexTheSeriesListing(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	for _, title := range []string{"The Wire", "Babylon 5", "Alias", "12 Monkeys"} {
		f.seedTitledSeries(t, libraryID, title, true)
	}
	// Shows whose tv_series row never landed are missing from /tv, so counting one would shift every later letter
	f.seedTitledSeries(t, libraryID, "Andor", false)

	for _, order := range []string{"asc", "desc"} {
		t.Run("the "+order+" index lines up with /tv", func(t *testing.T) {
			scope := "library_id=" + libraryID.String() + "&sort=title&order=" + order
			titles := f.listedTitles(t, "/api/tv?"+scope+"&limit=50")
			want := clientLetterIndex(titles)
			if got := f.letterIndex(t, scope+"&listing=series"); !reflect.DeepEqual(got, want) {
				t.Errorf("letters = %+v, want %+v for %v", got, want, titles)
			}
		})
	}
}

// Library-scoped, the series listing filters on the tv_series row, so a reclassified show keeps its position
func TestSeriesLettersCountAReclassifiedShow(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	f.seedTitledSeries(t, libraryID, "Alias", true)
	docID := f.seedMedia(t, libraryID, "documentary_series")
	f.exec(`UPDATE media SET title = $2 WHERE id = $1`, docID, "Planet Earth")
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, uuid.New(), docID)
	f.seedTitledSeries(t, libraryID, "The Wire", true)

	scope := "library_id=" + libraryID.String() + "&sort=title&order=asc"
	titles := f.listedTitles(t, "/api/tv?"+scope+"&limit=50")
	want := clientLetterIndex(titles)
	if got := f.letterIndex(t, scope+"&listing=series"); !reflect.DeepEqual(got, want) {
		t.Errorf("letters = %+v, want %+v for %v", got, want, titles)
	}
}

func TestArticleOnlyTitleKeepsItsOwnLetter(t *testing.T) {
	cases := []struct {
		name  string
		title string
		want  string
	}{
		{"a title that is only an article", "The ", "T"},
		{"a title that is only an elided article", "L'", "L"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			libraryID := f.seedLibrary(t, true)
			for _, title := range []string{tc.title, "Matrix", "Alien"} {
				f.seedTitledMovie(t, libraryID, title)
			}
			scope := "library_id=" + libraryID.String() + "&type=movie&sort=title&order=asc"

			want := []letterIndexEntry{{tc.want, 0}, {"A", 1}, {"M", 2}}
			if got := f.letterIndex(t, scope); !reflect.DeepEqual(got, want) {
				t.Errorf("letters = %+v, want %+v", got, want)
			}
		})
	}
}

func (f *authzFixture) seedTitledAudiobook(t *testing.T, libraryID uuid.UUID, title, series string) uuid.UUID {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, "audiobook")
	f.seedFile(t, mediaID, 1)
	f.exec(`UPDATE media SET title = $2, book_series = NULLIF($3, '') WHERE id = $1`, mediaID, title, series)
	return mediaID
}

// The grouped grid orders on the raw title, as lib/sortLetter.ts getRawSortLetter reads it
func clientRawSortLetter(title string) string {
	runes := []rune(strings.ToUpper(strings.TrimSpace(title)))
	if len(runes) > 0 && runes[0] >= 'A' && runes[0] <= 'Z' {
		return string(runes[0])
	}
	return "#"
}

func clientRawLetterIndex(titles []string) []letterIndexEntry {
	entries := []letterIndexEntry{}
	seen := map[string]bool{}
	for index, title := range titles {
		letter := clientRawSortLetter(title)
		if seen[letter] {
			continue
		}
		seen[letter] = true
		entries = append(entries, letterIndexEntry{Letter: letter, Index: index})
	}
	return entries
}

func TestBookSeriesLettersIndexTheGroupedListing(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	// One book over the threshold collapses the series into a single entry, a series under it stays as its books
	for _, title := range []string{"The Eye of the World", "The Great Hunt", "The Dragon Reborn", "The Shadow Rising"} {
		f.seedTitledAudiobook(t, libraryID, title, "Wheel of Time")
	}
	for _, title := range []string{"Dune", "Dune Messiah"} {
		f.seedTitledAudiobook(t, libraryID, title, "Dune")
	}
	for _, title := range []string{"The Hobbit", "1984", "a Memory Called Empire"} {
		f.seedTitledAudiobook(t, libraryID, title, "")
	}

	scope := "library_id=" + libraryID.String() + "&sort=title"
	titles := f.listedTitles(t, "/api/audiobooks?group=1&"+scope+"&order=asc&limit=50")
	wantTitles := []string{"1984", "a Memory Called Empire", "Dune", "Dune Messiah", "The Hobbit", "Wheel of Time"}
	if !reflect.DeepEqual(titles, wantTitles) {
		t.Fatalf("grouped listing is %v, want %v", titles, wantTitles)
	}

	for _, order := range []string{"asc", "desc"} {
		t.Run("the "+order+" index lines up with the grouped listing", func(t *testing.T) {
			titles := f.listedTitles(t, "/api/audiobooks?group=1&"+scope+"&order="+order+"&limit=50")
			want := clientRawLetterIndex(titles)
			if got := f.letterIndex(t, scope+"&order="+order+"&listing=book_series"); !reflect.DeepEqual(got, want) {
				t.Errorf("letters = %+v, want %+v for %v", got, want, titles)
			}
		})
	}

	// The article is part of the raw letter, so the standalone book sits under T and not under H
	want := []letterIndexEntry{{"#", 0}, {"A", 1}, {"D", 2}, {"T", 4}, {"W", 5}}
	if got := f.letterIndex(t, scope+"&order=asc&listing=book_series"); !reflect.DeepEqual(got, want) {
		t.Errorf("letters = %+v, want %+v", got, want)
	}
}
