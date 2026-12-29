// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the stored person details behind the person page and the sweep that fills them

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func (f *authzFixture) seedPerson(t *testing.T, mediaID uuid.UUID, name string, tmdbID int64) uuid.UUID {
	t.Helper()
	personID := uuid.New()
	f.exec(`INSERT INTO people (id, tmdb_person_id, name) VALUES ($1, $2, $3)`, personID, tmdbID, name)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM people WHERE id = $1`, personID) })
	f.exec(`INSERT INTO media_cast (media_id, person_id, character, cast_order) VALUES ($1, $2, 'Lead', 0)`, mediaID, personID)
	return personID
}

// The page answers from the database, so no TMDB key is configured here
func TestThePersonPageServesTheStoredDetails(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	personID := f.seedPerson(t, f.seedMedia(t, library, "movie"), "Christian Bale", 3894)
	f.exec(`INSERT INTO person_details (person_id, biography, lookup_language, birthday, place_of_birth, known_for, imdb_id, fetched_at)
		VALUES ($1, 'Born in Wales.', 'en-US', $2, 'Haverfordwest, Wales, UK', 'Acting', 'nm0000288', NOW())`,
		personID, time.Date(1974, 1, 30, 0, 0, 0, 0, time.UTC))

	recorder := f.do(t, http.MethodGet, "/api/people/"+personID.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("person answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Person struct {
			Name         string `json:"name"`
			Biography    string `json:"biography"`
			Birthday     string `json:"birthday"`
			PlaceOfBirth string `json:"place_of_birth"`
			IMDBID       string `json:"imdb_id"`
			TMDBPersonID int64  `json:"tmdb_person_id"`
		} `json:"person"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Person.Biography != "Born in Wales." || body.Person.Birthday != "1974-01-30" || body.Person.PlaceOfBirth != "Haverfordwest, Wales, UK" ||
		body.Person.IMDBID != "nm0000288" || body.Person.TMDBPersonID != 3894 {
		t.Errorf("person = %+v, want the stored details", body.Person)
	}
}

// People nobody asked about yet are fetched, and an empty lookup is asked again only after a month
func TestThePersonFillTakesMissingAndStaleRows(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, library, "movie")
	missing := f.seedPerson(t, mediaID, "Missing", 1)
	stale := f.seedPerson(t, mediaID, "Stale", 2)
	fresh := f.seedPerson(t, mediaID, "Fresh", 3)
	filled := f.seedPerson(t, mediaID, "Filled", 4)
	f.exec(`INSERT INTO person_details (person_id, fetched_at) VALUES ($1, $2)`, stale, time.Now().UTC().Add(-40*24*time.Hour))
	f.exec(`INSERT INTO person_details (person_id, fetched_at) VALUES ($1, $2)`, fresh, time.Now().UTC().Add(-time.Hour))
	f.exec(`INSERT INTO person_details (person_id, biography, fetched_at) VALUES ($1, 'A biography.', $2)`, filled, time.Now().UTC().Add(-400*24*time.Hour))

	targets, err := f.server.pendingPersonDetails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pending := map[uuid.UUID]bool{}
	for _, target := range targets {
		pending[target.id] = true
	}
	if len(pending) != 2 || !pending[missing] || !pending[stale] {
		t.Errorf("pending = %v, want the missing and the stale person", pending)
	}
}

func TestStoredDetailsAreLookedUpAgainWhenTheyAreDue(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	retry := 30 * 24 * time.Hour
	cases := []struct {
		name                string
		stored, wanted, bio string
		fetchedAt           time.Time
		due                 bool
	}{
		{"a changed provider language asks again", "en-US", "de-CH", "Born in Wales.", now.Add(-time.Hour), true},
		{"an English fallback for the language asked in is kept", "de-CH", "de-CH", "Born in Wales.", now.Add(-400 * 24 * time.Hour), false},
		{"an empty lookup waits for the retry window", "de-CH", "de-CH", "", now.Add(-time.Hour), false},
		{"an empty lookup past the window asks again", "de-CH", "de-CH", "", now.Add(-40 * 24 * time.Hour), true},
	}
	for _, tc := range cases {
		if got := detailsDue(tc.stored, tc.wanted, tc.bio, tc.fetchedAt, now, retry); got != tc.due {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.due)
		}
	}
}

func TestTheSeriesDetailCarriesTheAgeRating(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'tv' WHERE id = $1`, library)
	var seriesMedia uuid.UUID
	f.seedEpisodes(t, library)
	if err := f.db.QueryRow(`SELECT id FROM media WHERE library_id = $1 AND media_type = 'tv_series'`, library).Scan(&seriesMedia); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media SET certification = '16', certification_age = 16 WHERE id = $1`, seriesMedia)
	f.linkGenre(t, seriesMedia, "Drama")

	recorder := f.do(t, http.MethodGet, "/api/tv/"+seriesMedia.String(), "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("series answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Certification    string `json:"certification"`
		CertificationAge int    `json:"certification_age"`
		Genres           []struct {
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Certification != "16" || body.CertificationAge != 16 {
		t.Errorf("series rating = %q age %d, want 16", body.Certification, body.CertificationAge)
	}
	if len(body.Genres) != 1 || body.Genres[0].Name != "Drama" {
		t.Errorf("series genres = %v, want Drama", body.Genres)
	}
}
