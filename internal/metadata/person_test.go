// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the person details fetch and its language fallback

package metadata

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TMDB answers an untranslated biography as an empty string, which must not become an empty page
func TestPersonBiographyFallsBackToEnglish(t *testing.T) {
	var languages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		language := r.URL.Query().Get("language")
		languages = append(languages, language)
		w.Header().Set("Content-Type", "application/json")
		biography := ""
		if language == "" {
			biography = "Born in Tulsa, he started acting in the late eighties."
		}
		fmt.Fprintf(w, `{"biography": %q, "birthday": "1970-07-30", "deathday": null, "place_of_birth": "Tulsa, Oklahoma, USA",
			"known_for_department": "Acting", "homepage": null, "imdb_id": null, "external_ids": {"imdb_id": "nm0000001"}}`, biography)
	}))
	t.Cleanup(srv.Close)
	p := &TMDBProvider{APIKey: "test", Language: "de-DE", client: srv.Client(), baseURL: srv.URL}

	details, err := p.GetPerson(287)
	if err != nil {
		t.Fatal(err)
	}
	if details.Biography == "" {
		t.Errorf("biography = %q, want the English text", details.Biography)
	}
	if details.Birthday == nil || details.Birthday.Year() != 1970 || details.Deathday != nil {
		t.Errorf("dates = %v and %v, want the 1970 birthday and no death", details.Birthday, details.Deathday)
	}
	if details.PlaceOfBirth != "Tulsa, Oklahoma, USA" || details.KnownFor != "Acting" || details.IMDBID != "nm0000001" {
		t.Errorf("facts = %+v", details)
	}
	if fmt.Sprint(languages) != "[de-DE ]" {
		t.Errorf("requests went out for languages %q, want the library language and then English", languages)
	}
}
