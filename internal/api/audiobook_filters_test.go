// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the audiobook grid filters, the genre editor endpoints and the admin search while a provider is busy

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

type groupedEntryBody struct {
	Title     string `json:"title"`
	MediaType string `json:"media_type"`
	BookCount int    `json:"book_count"`
}

func (f *authzFixture) groupedAudiobooks(t *testing.T, query string) []groupedEntryBody {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/audiobooks?group=1&sort=title&order=asc&limit=50&"+query, "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("grouped audiobooks answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Media []groupedEntryBody `json:"media"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Media
}

func TestTheGroupedAudiobookGridShowsASeriesWhereMostOfItsBooksAre(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	genre := "True Crime " + uuid.NewString()[:8]
	books := map[string]uuid.UUID{}
	for _, title := range []string{"Band 1", "Band 2", "Band 3", "Band 4"} {
		books[title] = f.seedTitledAudiobook(t, libraryID, title, "Lebenswege")
	}
	books["Einzelband"] = f.seedTitledAudiobook(t, libraryID, "Einzelband", "")
	f.seedTitledAudiobook(t, libraryID, "Ohne Genre", "")
	f.linkGenre(t, books["Band 3"], genre)
	f.linkGenre(t, books["Einzelband"], genre)
	scope := "library_id=" + libraryID.String()
	byGenre := scope + "&genre=" + url.QueryEscape(genre)

	if got := f.groupedAudiobooks(t, byGenre); !reflect.DeepEqual(got, []groupedEntryBody{{Title: "Einzelband", MediaType: "audiobook", BookCount: 1}}) {
		t.Errorf("with 1 of 4 books in the genre the listing is %+v, want only the standalone book", got)
	}

	f.linkGenre(t, books["Band 1"], genre)
	got := f.groupedAudiobooks(t, byGenre)
	want := []groupedEntryBody{
		{Title: "Einzelband", MediaType: "audiobook", BookCount: 1},
		{Title: "Lebenswege", MediaType: "book_series", BookCount: 4},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with 2 of 4 books in the genre the listing is %+v, want the series counted whole", got)
	}
	titles := make([]string, 0, len(got))
	for _, entry := range got {
		titles = append(titles, entry.Title)
	}
	letters := f.letterIndex(t, scope+"&sort=title&order=asc&listing=book_series&genre="+url.QueryEscape(genre))
	if wantLetters := clientRawLetterIndex(titles); !reflect.DeepEqual(letters, wantLetters) {
		t.Errorf("letters = %+v, want %+v for %v", letters, wantLetters, titles)
	}

	all := f.groupedAudiobooks(t, scope)
	if len(all) != 3 || fmt.Sprint(all[1]) != fmt.Sprint(groupedEntryBody{Title: "Lebenswege", MediaType: "book_series", BookCount: 4}) {
		t.Errorf("unfiltered listing = %+v, want the series collapsed with its 4 books", all)
	}
}

func TestABusyProviderAnswersServiceUnavailable(t *testing.T) {
	status, msg := providerHTTPError(fmt.Errorf("musicbrainz.org is not asked again: %w", metadata.ErrProviderBusy))
	if status != http.StatusServiceUnavailable || msg != "The provider is busy. Try again in a minute" {
		t.Errorf("busy provider = %d %q, want 503 with a retry hint", status, msg)
	}
	if status, _ := providerHTTPError(fmt.Errorf("HTTP 404")); status != http.StatusBadGateway {
		t.Errorf("other provider failure = %d, want 502", status)
	}
}

func TestTheMetadataEditorReplacesGenres(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET language = 'de-DE' WHERE id = $1`, libraryID)
	movie := f.seedMedia(t, libraryID, "movie")
	apply := metadata.ApplyContext{Context: context.Background(), DB: f.db}
	if err := apply.ApplyGenres(movie, []string{"Drama", "Krimi"}, false); err != nil {
		t.Fatal(err)
	}
	patch := func(mediaID uuid.UUID, body string) {
		t.Helper()
		recorder := f.do(t, http.MethodPatch, "/api/admin/media/"+mediaID.String()+"/metadata", body, f.adminToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("PATCH answered %d: %s", recorder.Code, recorder.Body.String())
		}
	}

	patch(movie, `{"title":"Authz Title","genres":["Krimi","Comedy","Heist"]}`)
	if got := f.genreNames(t, movie); got != "Heist|Komödie|Krimi" {
		t.Errorf("edited genres = %s, want Drama gone, Comedy in German and the new name kept", got)
	}
	patch(movie, `{"title":"Authz Title"}`)
	if got := f.genreNames(t, movie); got != "Heist|Komödie|Krimi" {
		t.Errorf("an edit without genres changed them to %s", got)
	}
	patch(movie, `{"title":"Authz Title","genres":[]}`)
	if got := f.genreNames(t, movie); got != "" {
		t.Errorf("an empty genre list left %s", got)
	}

	book := f.seedMedia(t, libraryID, "audiobook")
	patch(book, `{"title":"Authz Title","genres":["Hörspiel","Familienleben"]}`)
	if got := f.genreNames(t, book); got != "Hörspiel" {
		t.Errorf("audiobook genres = %s, want only the curated Hörspiel", got)
	}

	choices := func(mediaID uuid.UUID) []string {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/admin/media/"+mediaID.String()+"/metadata", "", f.adminToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var body struct {
			GenreChoices []string `json:"genre_choices"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.GenreChoices
	}
	if got := choices(book); len(got) == 0 || got[0] != "Krimi" {
		t.Errorf("audiobook genre choices = %v, want the curated list in German", got)
	}
	if got := choices(movie); got != nil {
		t.Errorf("movie genre choices = %v, want none", got)
	}
}
