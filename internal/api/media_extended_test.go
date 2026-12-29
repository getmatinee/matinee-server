// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the stored title facts behind the detail page and the cast sync that fills them

package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
)

// Opening a detail page must not wait on a provider, so the facts come from the row even without a TMDB key
func TestTheDetailPageFactsComeFromTheDatabase(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, library, "movie")
	f.exec(`UPDATE media SET tagline = 'Help is coming', studios = '["Legendary Pictures","Syncopy"]', director = 'Christopher Nolan',
		production_status = 'Released', imdb_id = 'tt0816692', original_language = 'en', cast_synced_at = NOW() WHERE id = $1`, mediaID)

	recorder := f.do(t, http.MethodGet, "/api/media/"+mediaID.String()+"/extended", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("extended answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Available bool               `json:"available"`
		Details   mediaFactsResponse `json:"details"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Available || body.Details.Tagline != "Help is coming" || body.Details.Director != "Christopher Nolan" ||
		len(body.Details.ProductionCompanies) != 2 || body.Details.IMDBID != "tt0816692" || body.Details.Status != "Released" {
		t.Errorf("extended = %+v, want the stored facts", body)
	}
}

// Taglines an admin or an NFO put there are never replaced by the provider's
func TestTheCastSyncFillsOnlyMissingFacts(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, library, "movie")
	f.exec(`UPDATE media SET tagline = 'From the NFO' WHERE id = $1`, mediaID)
	ext := &metadata.ExtendedDetails{
		Tagline: "From TMDB", Director: "Christopher Nolan", Studios: []string{"Syncopy"},
		IMDBID: "tt0816692",
	}

	fill := func() bool {
		t.Helper()
		tx, err := f.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		filled, err := fillTitleFacts(t.Context(), tx, mediaID, ext)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return filled
	}
	if !fill() {
		t.Fatal("missing facts were not reported as filled")
	}
	var tagline, director, studios, imdbID string
	if err := f.db.QueryRow(`SELECT tagline, director, studios, imdb_id FROM media WHERE id = $1`, mediaID).Scan(&tagline, &director, &studios, &imdbID); err != nil {
		t.Fatal(err)
	}
	if tagline != "From the NFO" || director != "Christopher Nolan" || studios != `["Syncopy"]` || imdbID != "tt0816692" {
		t.Errorf("stored tagline=%q director=%q studios=%q imdb=%q", tagline, director, studios, imdbID)
	}
	if fill() {
		t.Error("a second sync with nothing new reported filled facts, which would rewrite the NFO again")
	}
}

// Titles scanned without trailers per language carry only the link of the library language
func TestTheCastSyncGivesAnEarlierTitleItsTrailersPerLanguage(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, library, "movie")
	f.exec(`UPDATE media SET trailer_url = 'https://www.youtube.com/watch?v=stored' WHERE id = $1`, mediaID)
	ext := &metadata.ExtendedDetails{}
	ext.Trailer = "https://www.youtube.com/watch?v=en"
	ext.Trailers = map[string]string{"de": "https://www.youtube.com/watch?v=de"}

	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if filled, err := fillTitleFacts(t.Context(), tx, mediaID, ext); err != nil || !filled {
		t.Fatalf("filled = %v, err = %v, want the trailers stored", filled, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var link, trailers string
	if err := f.db.QueryRow(`SELECT trailer_url, trailers FROM media WHERE id = $1`, mediaID).Scan(&link, &trailers); err != nil {
		t.Fatal(err)
	}
	if link != "https://www.youtube.com/watch?v=stored" || trailers != `{"de":"https://www.youtube.com/watch?v=de"}` {
		t.Errorf("stored trailer_url=%q trailers=%q", link, trailers)
	}
}

// The mark is no fact of the title, so it must not report a fill, which would rewrite the NFO of every title without a trailer
func TestATitleWithoutATrailerIsMarkedOnlyWhenTheProviderWasAsked(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	cases := []struct {
		name   string
		stored any
		asked  bool
		found  map[string]string
		want   string
		filled bool
	}{
		{name: "asked and none marks the title", stored: nil, asked: true, want: "{}"},
		{name: "not asked leaves the title for a later sync", stored: nil, asked: false, want: ""},
		{name: "not asked keeps an earlier mark", stored: "{}", asked: false, want: "{}"},
		{name: "a trailer found later replaces the mark", stored: "{}", asked: true,
			found: map[string]string{"de": "https://www.youtube.com/watch?v=de"}, want: `{"de":"https://www.youtube.com/watch?v=de"}`, filled: true},
		{name: "stored trailers survive an answer without any", stored: `{"en":"https://www.youtube.com/watch?v=en"}`, asked: true,
			want: `{"en":"https://www.youtube.com/watch?v=en"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mediaID := f.seedMedia(t, library, "movie")
			f.exec(`UPDATE media SET trailers = $2 WHERE id = $1`, mediaID, tc.stored)
			tx, err := f.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			filled, err := fillTitleFacts(t.Context(), tx, mediaID, &metadata.ExtendedDetails{Trailers: tc.found, TrailersAsked: tc.asked})
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var column sql.NullString
			if err := f.db.QueryRow(`SELECT trailers FROM media WHERE id = $1`, mediaID).Scan(&column); err != nil {
				t.Fatal(err)
			}
			if column.String != tc.want || filled != tc.filled {
				t.Errorf("trailers = %q, filled = %v, want %q and %v", column.String, filled, tc.want, tc.filled)
			}
		})
	}
}
