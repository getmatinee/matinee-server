// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for one genre name per library language, the music genre cleanup and the tag rule for album genres

package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestGenresArriveInTheLibraryLanguage(t *testing.T) {
	cases := []struct {
		name     string
		genres   []string
		language string
		kind     GenreKind
		want     string
	}{
		{"English names from an NFO become German", []string{"Adventure", "Comedy", "Family"}, "de-DE", SeriesGenres, "Abenteuer|Komödie|Familie"},
		{"German names go back to English in an English library", []string{"Komödie", "Krimi"}, "en-US", MovieGenres, "Comedy|Crime"},
		{"a documentary is one genre in both spellings", []string{"Documentary", "Dokumentarfilm"}, "de-DE", MovieGenres, "Dokumentarfilm"},
		{"combined series genres split into their parts", []string{"Sci-Fi & Fantasy", "Action & Adventure"}, "de-DE", SeriesGenres, "Science Fiction|Fantasy|Action|Abenteuer"},
		{"a split part that is already there is kept once", []string{"Fantasy", "Sci-Fi & Fantasy"}, "de-DE", SeriesGenres, "Fantasy|Science Fiction"},
		{"a TVDB spelling maps to its genre", []string{"Children", "Suspense"}, "de-DE", SeriesGenres, "Kids|Thriller"},
		{"a film genre name that suits no series is replaced for series", []string{"War"}, "de-DE", SeriesGenres, "Krieg"},
		{"unknown names stay as they came", []string{"Anime", "Mini-Series"}, "de-DE", SeriesGenres, "Anime|Mini-Series"},
		{"a language without names falls back to English", []string{"Komödie"}, "nl-NL", MovieGenres, "Comedy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(LocalizeGenres(tc.genres, tc.language, tc.kind), "|"); got != tc.want {
				t.Errorf("LocalizeGenres(%v, %s) = %s, want %s", tc.genres, tc.language, got, tc.want)
			}
		})
	}
}

// Spellings claimed by two genres would translate one into the other
func TestEveryGenreSpellingNamesOneGenre(t *testing.T) {
	owners := map[string]string{}
	claim := func(concept, spelling string) {
		key := GenreFoldKey(spelling)
		if owner, ok := owners[key]; ok && owner != concept {
			t.Errorf("%q belongs to both %s and %s", spelling, owner, concept)
		}
		owners[key] = concept
	}
	for concept, genre := range genreConcepts {
		for _, name := range genre.names {
			claim(concept, name)
		}
		for _, name := range genre.seriesNames {
			claim(concept, name)
		}
		for _, alias := range genre.aliases {
			claim(concept, alias)
		}
	}
}

func TestMusicGenreSpellingsCollapse(t *testing.T) {
	got := strings.Join(CleanMusicGenres([]string{"Hip-hop", "Rap/Hip Hop", "hip hop", "2004", "Pop-Rock;Pop Rock"}), "|")
	if want := "Hip-hop|Rap|Pop-Rock"; got != want {
		t.Errorf("CleanMusicGenres = %s, want %s", got, want)
	}
}

func TestAGenreSpellingLinksToTheStoredRow(t *testing.T) {
	db := dbtest.Open(t)
	first, second := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{first, second} {
		if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Album', 'music')`, id); err != nil {
			t.Fatal(err)
		}
	}
	apply := &ApplyContext{Context: context.Background(), DB: db}
	if err := apply.ApplyGenres(first, []string{"Hip Hop"}, false); err != nil {
		t.Fatal(err)
	}
	if err := apply.ApplyGenres(second, []string{"Hip-hop"}, false); err != nil {
		t.Fatal(err)
	}
	var rows, linked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM genres`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_genres mg JOIN genres g ON g.id = mg.genre_id WHERE g.name = 'Hip Hop'`).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || linked != 2 {
		t.Errorf("%d genre rows with %d links to Hip Hop, want one row linked twice", rows, linked)
	}
}

func TestProviderGenresFillOnlyAlbumsWithoutTagGenres(t *testing.T) {
	db := dbtest.Open(t)
	apply := &ApplyContext{Context: context.Background(), DB: db, Settings: models.MetadataSettings{}}
	album := func(trackGenres string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Album', 'music')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO media_files (media_id, file_path, genres) VALUES ($1, $2, $3)`, id, "music/"+id.String()+".flac", trackGenres); err != nil {
			t.Fatal(err)
		}
		if err := apply.ApplyGenres(id, []string{"Tagged"}, false); err != nil {
			t.Fatal(err)
		}
		return id
	}
	genres := func(id uuid.UUID) string {
		t.Helper()
		var names string
		if err := db.QueryRow(`SELECT COALESCE(MIN(g.name), '') FROM media_genres mg JOIN genres g ON g.id = mg.genre_id WHERE mg.media_id = $1`, id).Scan(&names); err != nil {
			t.Fatal(err)
		}
		return names
	}
	tagged, untagged := album(`["Tagged"]`), album(`[]`)
	for _, id := range []uuid.UUID{tagged, untagged} {
		if err := apply.ApplyAlbumDetails(id, "/nonexistent/album/track.flac", &AlbumDetails{Title: "Album", Genres: []string{"Provider"}}, "musicbrainz", false); err != nil {
			t.Fatal(err)
		}
	}
	if got := genres(tagged); got != "Tagged" {
		t.Errorf("an album whose tracks carry genre tags got %q", got)
	}
	if got := genres(untagged); got != "Provider" {
		t.Errorf("an album without genre tags got %q, want the provider genre", got)
	}
}

func TestSeriesGenresAreStoredInTheLibraryLanguage(t *testing.T) {
	db := dbtest.Open(t)
	mediaID := uuid.New()
	if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Die Biene Maja', 'tv_series')`, mediaID); err != nil {
		t.Fatal(err)
	}
	apply := &ApplyContext{Context: context.Background(), DB: db, Settings: models.MetadataSettings{ProviderLanguage: "de-DE"}}
	details := &TVDetails{Title: "Die Biene Maja", Genres: []string{"Adventure", "Comedy", "Sci-Fi & Fantasy"}}
	if err := apply.ApplyTVDetails(mediaID, t.TempDir(), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT g.name FROM media_genres mg JOIN genres g ON g.id = mg.genre_id WHERE mg.media_id = $1 ORDER BY g.name`, mediaID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(names, "|"), "Abenteuer|Fantasy|Komödie|Science Fiction"; got != want {
		t.Errorf("stored genres = %s, want %s", got, want)
	}
	if strings.Join(details.Genres, "|") != "Adventure|Comedy|Sci-Fi & Fantasy" {
		t.Error("applying changed the caller's details")
	}
}
