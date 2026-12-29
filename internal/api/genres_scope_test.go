// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the genre list narrows to one library and that the car tree opens a genre onto its albums

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (f *carFixture) seedGenre(t *testing.T, mediaID uuid.UUID, name string) uuid.UUID {
	t.Helper()
	genreID := uuid.New()
	f.exec(`INSERT INTO genres (id, name) VALUES ($1, $2)`, genreID, name)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM genres WHERE id = $1`, genreID) })
	f.exec(`INSERT INTO media_genres (media_id, genre_id) VALUES ($1, $2)`, mediaID, genreID)
	return genreID
}

func (f *carFixture) genres(t *testing.T, query string) []string {
	t.Helper()
	rec := f.do(t, http.MethodGet, "/api/genres"+query, "", f.viewerToken, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("genres%s answered %d: %s", query, rec.Code, rec.Body.String())
	}
	var genres []models.Genre
	if err := json.Unmarshal(rec.Body.Bytes(), &genres); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(genres))
	for _, g := range genres {
		names = append(names, g.Name)
	}
	return names
}

func TestGenreListNarrowsToTheLibrary(t *testing.T) {
	f := newCarFixture(t)
	metalLib := f.seedAudioLibrary(t, true, false)
	jazzLib := f.seedAudioLibrary(t, true, false)
	metal := f.seedAlbumByArtist(t, metalLib, "Iron Band", "Loud")
	jazz := f.seedAlbumByArtist(t, jazzLib, "Smooth Trio", "Quiet")
	f.seedGenre(t, metal, "Metal")
	f.seedGenre(t, jazz, "Jazz")

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"the type alone lists both", "?type=music", []string{"Jazz", "Metal"}},
		{"the library alone narrows", "?library_id=" + metalLib.String(), []string{"Metal"}},
		{"type and library agree", "?type=music&library_id=" + jazzLib.String(), []string{"Jazz"}},
		{"a foreign type in the library lists nothing", "?type=movie&library_id=" + jazzLib.String(), []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := f.genres(t, tc.query)
			if len(got) != len(tc.want) {
				t.Fatalf("genres = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("genres = %v, want %v", got, tc.want)
				}
			}
		})
	}
	if code := f.do(t, http.MethodGet, "/api/genres?library_id=nope", "", f.viewerToken, false).Code; code != http.StatusBadRequest {
		t.Errorf("a malformed library id answered %d, want 400", code)
	}
}

func TestCarGenresOpenOntoTheirAlbums(t *testing.T) {
	f := newCarFixture(t)
	granted := f.seedAudioLibrary(t, true, false)
	hidden := f.seedAudioLibrary(t, false, false)
	loud := f.seedAlbumByArtist(t, granted, "Iron Band", "Loud")
	quiet := f.seedAlbumByArtist(t, granted, "Smooth Trio", "Quiet")
	secret := f.seedAlbumByArtist(t, hidden, "Iron Band", "Secret")
	metal := f.seedGenre(t, loud, "Metal")
	f.seedGenre(t, quiet, "Jazz")
	f.exec(`INSERT INTO media_genres (media_id, genre_id) VALUES ($1, $2)`, secret, metal)

	root := itemIDs(f.browse(t, "root"))
	found := false
	for _, id := range root {
		if id == "genres" {
			found = true
		}
	}
	if !found {
		t.Fatalf("root %v has no genres node", root)
	}
	genres := f.browse(t, "genres")
	if len(genres) != 2 || genres[0].Title != "Jazz" || genres[1].ID != "genre/"+metal.String() {
		t.Fatalf("genres node = %+v", genres)
	}
	albums := itemIDs(f.browse(t, "genre/"+metal.String()))
	if len(albums) != 1 || albums[0] != "album/"+loud.String() {
		t.Errorf("metal albums = %v, want only the granted loud album", albums)
	}
	if items := f.browse(t, "genre/not-a-uuid"); len(items) != 0 {
		t.Errorf("a malformed genre id listed %d items", len(items))
	}
}
