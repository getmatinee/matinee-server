// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the related-media scoring, what it ranks, what it refuses and how it differs from a genre listing

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// One title to seed, with everything the scoring can read off it
type relatedItem struct {
	title     string
	mediaType string
	rating    float64
	year      int
	certAge   *int
	genres    []string
	keywords  []string
	cast      []string
}

func (f *authzFixture) seedRelated(t *testing.T, libraryID uuid.UUID, item relatedItem) uuid.UUID {
	t.Helper()
	mediaType := item.mediaType
	if mediaType == "" {
		mediaType = "movie"
	}
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type, rating_average, release_date, certification_age)
	        VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		mediaID, libraryID, item.title, mediaType, item.rating, fmt.Sprintf("%04d-01-01", item.year), item.certAge)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })

	// Every album needs a file, or the rule that hides empty albums removes it before the scoring
	if mediaType == "music" || mediaType == "audiobook" {
		f.exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, $3)`,
			uuid.New(), mediaID, fmt.Sprintf("audio/%s.flac", mediaID))
	}

	for _, vocab := range []struct {
		table, link, column string
		names               []string
	}{
		{"genres", "media_genres", "genre_id", item.genres},
		{"keywords", "media_keywords", "keyword_id", item.keywords},
	} {
		for _, name := range vocab.names {
			var id uuid.UUID
			if err := f.db.QueryRow(fmt.Sprintf(
				`INSERT INTO %s (id, name) VALUES ($1, $2)
				 ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id`, vocab.table),
				uuid.New(), name).Scan(&id); err != nil {
				t.Fatalf("intern %s %q: %v", vocab.table, name, err)
			}
			f.exec(fmt.Sprintf(`INSERT INTO %s (media_id, %s) VALUES ($1, $2)`, vocab.link, vocab.column), mediaID, id)
		}
	}

	for order, name := range item.cast {
		var personID uuid.UUID
		if err := f.db.QueryRow(`INSERT INTO people (id, name) VALUES ($1, $2) RETURNING id`,
			uuid.New(), name).Scan(&personID); err != nil {
			t.Fatalf("insert person %q: %v", name, err)
		}
		f.exec(`INSERT INTO media_cast (media_id, person_id, cast_order) VALUES ($1, $2, $3)`,
			mediaID, personID, order)
	}
	return mediaID
}

// Clears the shared vocabularies so one test's rare keyword cannot become the next one's common word
func (f *authzFixture) resetVocabularies(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM keywords`)
		_, _ = f.db.Exec(`DELETE FROM genres`)
		_, _ = f.db.Exec(`DELETE FROM people`)
	})
}

func relatedTitles(t *testing.T, recorder *httptest.ResponseRecorder) []string {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Media []struct {
			Title string `json:"title"`
		} `json:"media"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v: %s", err, recorder.Body.String())
	}
	titles := make([]string, 0, len(body.Media))
	for _, m := range body.Media {
		titles = append(titles, m.Title)
	}
	return titles
}

func (f *authzFixture) relatedTo(t *testing.T, mediaID uuid.UUID, token string, kids bool) []string {
	t.Helper()
	return relatedTitles(t, f.do(t, http.MethodGet, "/api/media/"+mediaID.String()+"/related", "", token, kids))
}

// The plain genre listing this endpoint replaces, one genre of the open title sorted by rating
func (f *authzFixture) genreLeaderboard(t *testing.T, genre string) []string {
	t.Helper()
	return relatedTitles(t, f.do(t, http.MethodGet,
		"/api/media?genre="+genre+"&sort=rating_average&order=desc", "", f.viewerToken, false))
}

func TestRelatedRanksSharedSignalsOverTheRatingLeaderboard(t *testing.T) {
	f := newAuthzFixture(t)
	f.resetVocabularies(t)
	library := f.seedLibrary(t, true)

	seed := f.seedRelated(t, library, relatedItem{
		title: "Seed Heist", rating: 7.0, year: 2010,
		genres: []string{"Drama", "Crime"}, keywords: []string{"bank robbery", "heist gone wrong"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Vault Job", rating: 6.0, year: 2012,
		genres: []string{"Drama", "Crime"}, keywords: []string{"bank robbery", "heist gone wrong"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Grand Romance", rating: 9.8, year: 1998, genres: []string{"Drama"},
	})

	// Sorted by rating, the genre row puts the seed itself in its own recommendations
	leaderboard := f.genreLeaderboard(t, "Drama")
	if len(leaderboard) == 0 || leaderboard[0] != "Grand Romance" {
		t.Fatalf("the genre listing no longer leads with the top-rated drama: %v", leaderboard)
	}
	if !slices.Contains(leaderboard, "Seed Heist") {
		t.Fatalf("the genre listing no longer returns the seed: %v", leaderboard)
	}

	got := f.relatedTo(t, seed, f.viewerToken, false)
	if len(got) == 0 || got[0] != "Vault Job" {
		t.Errorf("related = %v, want the shared-keyword title first", got)
	}
	if slices.Contains(got, "Seed Heist") {
		t.Errorf("the seed appears in its own recommendations: %v", got)
	}
}

func TestRelatedPrefersARareKeywordOverACommonGenre(t *testing.T) {
	f := newAuthzFixture(t)
	f.resetVocabularies(t)
	library := f.seedLibrary(t, true)

	seed := f.seedRelated(t, library, relatedItem{
		title: "Seed Loop", rating: 7.0, year: 2000,
		genres: []string{"Drama"}, keywords: []string{"time loop"},
	})
	// Both candidates sit the same distance from the seed in release year, so only the overlap terms separate them
	f.seedRelated(t, library, relatedItem{
		title: "Rare Keyword", rating: 5.0, year: 2005,
		genres: []string{"Western"}, keywords: []string{"time loop"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Common Genre", rating: 9.5, year: 1995, genres: []string{"Drama"},
	})
	for i := range 8 {
		f.seedRelated(t, library, relatedItem{
			title: fmt.Sprintf("Filler Drama %d", i), rating: 4.0, year: 1970, genres: []string{"Drama"},
		})
	}

	got := f.relatedTo(t, seed, f.viewerToken, false)
	rare, common := slices.Index(got, "Rare Keyword"), slices.Index(got, "Common Genre")
	if rare < 0 || common < 0 {
		t.Fatalf("related = %v, want both candidates present", got)
	}
	if rare > common {
		t.Errorf("related = %v, want the rare keyword above the common genre despite its lower rating", got)
	}
}

func TestRelatedHidesWhatTheCallerMayNotSee(t *testing.T) {
	t.Run("a library the user was never granted", func(t *testing.T) {
		f := newAuthzFixture(t)
		f.resetVocabularies(t)
		granted, ungranted := f.seedLibrary(t, true), f.seedLibrary(t, false)

		shared := relatedItem{rating: 7.0, year: 2010, genres: []string{"Crime"}, keywords: []string{"bank robbery"}}
		shared.title = "Seed Heist"
		seed := f.seedRelated(t, granted, shared)
		shared.title = "Ungranted Twin"
		f.seedRelated(t, ungranted, shared)

		if got := f.relatedTo(t, seed, f.viewerToken, false); slices.Contains(got, "Ungranted Twin") {
			t.Errorf("related = %v, want nothing out of an ungranted library", got)
		}
	})

	t.Run("a title above the kids age limit", func(t *testing.T) {
		f := newAuthzFixture(t)
		f.resetVocabularies(t)
		library := f.seedLibrary(t, true)
		f.exec(`INSERT INTO kids_library_permissions (library_id, user_id) VALUES ($1, $2)`, library, f.admin)

		young, old := 6, 16
		shared := relatedItem{rating: 7.0, year: 2010, genres: []string{"Crime"}, keywords: []string{"bank robbery"}}
		shared.title, shared.certAge = "Seed Heist", &young
		seed := f.seedRelated(t, library, shared)
		shared.title, shared.certAge = "Grown Up Twin", &old
		f.seedRelated(t, library, shared)
		shared.title, shared.certAge = "Allowed Twin", &young
		f.seedRelated(t, library, shared)

		got := f.relatedTo(t, seed, f.adminToken, true)
		if slices.Contains(got, "Grown Up Twin") {
			t.Errorf("related = %v, want nothing above the kids age limit", got)
		}
		if !slices.Contains(got, "Allowed Twin") {
			t.Errorf("related = %v, want the title within the age limit to survive", got)
		}
	})
}

func TestRelatedStaysInsideTheMediaTypeFamily(t *testing.T) {
	f := newAuthzFixture(t)
	f.resetVocabularies(t)
	library := f.seedLibrary(t, true)

	seed := f.seedRelated(t, library, relatedItem{
		title: "Seed Heist", rating: 7.0, year: 2010, genres: []string{"Crime"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Crime Jazz", mediaType: "music", rating: 9.9, year: 2010, genres: []string{"Crime"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Crime Series", mediaType: "tv_series", rating: 6.0, year: 2011, genres: []string{"Crime"},
	})

	// Without a type filter the genre listing puts an album in a film's recommendations
	if leaderboard := f.genreLeaderboard(t, "Crime"); !slices.Contains(leaderboard, "Crime Jazz") {
		t.Fatalf("the genre listing no longer returns the album: %v", leaderboard)
	}

	got := f.relatedTo(t, seed, f.viewerToken, false)
	if slices.Contains(got, "Crime Jazz") {
		t.Errorf("related = %v, want no album next to a film", got)
	}
	if !slices.Contains(got, "Crime Series") {
		t.Errorf("related = %v, want a series to stay eligible next to a film", got)
	}
}

func TestRelatedCountsCastOverlap(t *testing.T) {
	f := newAuthzFixture(t)
	f.resetVocabularies(t)
	library := f.seedLibrary(t, true)

	seed := f.seedRelated(t, library, relatedItem{
		title: "Seed Heist", rating: 7.0, year: 2010,
		genres: []string{"Crime"}, cast: []string{"Ada Vega", "Bo Lind"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Same Faces", rating: 5.0, year: 2010, genres: []string{"Crime"},
	})
	f.seedRelated(t, library, relatedItem{
		title: "Strangers", rating: 5.0, year: 2010, genres: []string{"Crime"},
	})
	// Both candidates are otherwise identical, down to the rating that would break the tie
	f.exec(`INSERT INTO media_cast (media_id, person_id, cast_order)
	        SELECT (SELECT id FROM media WHERE title = 'Same Faces'), p.id, 0
	        FROM people p WHERE p.name = 'Ada Vega'`)

	got := f.relatedTo(t, seed, f.viewerToken, false)
	faces, strangers := slices.Index(got, "Same Faces"), slices.Index(got, "Strangers")
	if faces < 0 || strangers < 0 {
		t.Fatalf("related = %v, want both candidates present", got)
	}
	if faces > strangers {
		t.Errorf("related = %v, want the shared actor to rank above the stranger", got)
	}
}
