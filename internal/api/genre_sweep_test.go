// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the genre filter, the genre list of documentaries and the sweep that fixes stored genres

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (f *authzFixture) linkGenre(t *testing.T, mediaID uuid.UUID, name string) {
	t.Helper()
	var genreID uuid.UUID
	if err := f.db.QueryRow(`SELECT id FROM genres WHERE name = $1`, name).Scan(&genreID); err != nil {
		genreID = uuid.New()
		f.exec(`INSERT INTO genres (id, name) VALUES ($1, $2)`, genreID, name)
	}
	f.exec(`INSERT INTO media_genres (media_id, genre_id) VALUES ($1, $2)`, mediaID, genreID)
}

func (f *authzFixture) genreNames(t *testing.T, mediaID uuid.UUID) string {
	t.Helper()
	names, err := metadata.MediaGenreNames(context.Background(), f.db, mediaID)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, "|")
}

// Picking one genre must not list every genre whose name contains it
func TestTheGenreFilterMatchesTheWholeName(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	rock, hardRock := f.seedMedia(t, library, "movie"), f.seedMedia(t, library, "movie")
	f.linkGenre(t, rock, "Rock")
	f.linkGenre(t, hardRock, "Hard Rock")

	recorder := f.do(t, http.MethodGet, "/api/media?library_id="+library.String()+"&genre=rock", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("listing answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Media []struct {
			ID uuid.UUID `json:"id"`
		} `json:"media"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Media) != 1 || body.Media[0].ID != rock {
		t.Errorf("filtering rock listed %v, want only %s", body.Media, rock)
	}
}

// The documentaries page lists documentary series too, so its genre choices have to include theirs
func TestTheDocumentaryGenreListIncludesDocumentarySeries(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.linkGenre(t, f.seedMedia(t, library, "documentary_series"), "Reise")

	recorder := f.do(t, http.MethodGet, "/api/genres?type=documentary", "", f.adminToken, false)
	var genres []models.Genre
	if err := json.Unmarshal(recorder.Body.Bytes(), &genres); err != nil {
		t.Fatalf("genres answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if !slices.ContainsFunc(genres, func(g models.Genre) bool { return g.Name == "Reise" }) {
		t.Errorf("documentary genres = %v, want the documentary series genre", genres)
	}
}

func TestTheGenreSweepTranslatesAndMergesOnce(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET language = 'de-DE' WHERE id = $1`, library)
	series := f.seedMedia(t, library, "tv_series")
	f.linkGenre(t, series, "Comedy")
	f.linkGenre(t, series, "Sci-Fi & Fantasy")
	albums := []uuid.UUID{f.seedMedia(t, library, "music"), f.seedMedia(t, library, "music"), f.seedMedia(t, library, "music")}
	f.linkGenre(t, albums[0], "Hip-hop")
	f.linkGenre(t, albums[1], "Hip-hop")
	f.linkGenre(t, albums[2], "Hip Hop")

	sweep := func() {
		f.server.localizeStoredGenres()
		f.server.mergeDuplicateVocabulary()
		f.server.cleanupOrphanedVocabulary()
	}
	sweep()
	if got := f.genreNames(t, series); got != "Fantasy|Komödie|Science Fiction" {
		t.Errorf("series genres = %s, want them in German with the combined genre split", got)
	}
	for _, album := range albums {
		if got := f.genreNames(t, album); got != "Hip-hop" {
			t.Errorf("album genres = %s, want the spelling most albums use", got)
		}
	}

	state := func() string {
		t.Helper()
		var links int
		var ids string
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_genres`).Scan(&links); err != nil {
			t.Fatal(err)
		}
		rows, err := f.db.Query(`SELECT CAST(genre_id AS TEXT) FROM media_genres ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids += id
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	before := state()
	sweep()
	if after := state(); after != before {
		t.Error("a second sweep relinked genres the first one had already fixed")
	}
}

func TestTheGenreSweepNarrowsAudiobooksToTheCuratedList(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET language = 'de-DE', library_type = 'audiobooks' WHERE id = $1`, libraryID)
	apply := metadata.ApplyContext{Context: context.Background(), DB: f.db}
	mixed := f.seedMedia(t, libraryID, "audiobook")
	garbage := f.seedMedia(t, libraryID, "audiobook")
	if err := apply.ApplyGenres(mixed, []string{"Detektive & Spannung", "Kinder-Hörbücher", "Speech"}, false); err != nil {
		t.Fatal(err)
	}
	if err := apply.ApplyGenres(garbage, []string{"Non-Music", "Familienleben"}, false); err != nil {
		t.Fatal(err)
	}

	f.server.localizeStoredGenres()

	if got := f.genreNames(t, mixed); got != "Kinder|Krimi" {
		t.Errorf("mixed audiobook genres = %s, want the curated Kinder and Krimi", got)
	}
	if got := f.genreNames(t, garbage); got != "" {
		t.Errorf("garbage audiobook genres = %s, want none left", got)
	}
}
