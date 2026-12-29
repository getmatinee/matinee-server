// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that undated and unrated rows sort after the rest in both directions, instead of the Postgres NULLS FIRST default

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func (f *authzFixture) seedSortAlbum(t *testing.T, libraryID uuid.UUID, title, released string, rating float64) uuid.UUID {
	t.Helper()
	albumID := f.seedAlbum(t, libraryID, "")
	f.seedAlbumTrack(t, albumID, 1)
	var releaseDate, ratingAverage any
	if released != "" {
		releaseDate = released
	}
	if rating != 0 {
		ratingAverage = rating
	}
	f.exec(`UPDATE media SET title = $2, release_date = $3, rating_average = $4 WHERE id = $1`,
		albumID, title, releaseDate, ratingAverage)
	return albumID
}

func (f *authzFixture) listedTitles(t *testing.T, path string) []string {
	t.Helper()
	recorder := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", path, recorder.Code, recorder.Body.String())
	}
	var body struct {
		Media []struct {
			Title string `json:"title"`
		} `json:"media"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	titles := make([]string, 0, len(body.Media))
	for _, m := range body.Media {
		titles = append(titles, m.Title)
	}
	return titles
}

func TestListingSortsNullDatesAndRatingsLast(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"an undated album sorts after dated ones on release desc",
			"sort=release_date&order=desc", []string{"sort-new", "sort-old", "sort-blank"}},
		{"an undated album sorts after dated ones on release asc",
			"sort=release_date&order=asc", []string{"sort-old", "sort-new", "sort-blank"}},
		{"an unrated album sorts after rated ones on rating desc",
			"sort=rating_average&order=desc", []string{"sort-old", "sort-new", "sort-blank"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			libraryID := f.seedLibrary(t, true)
			f.seedSortAlbum(t, libraryID, "sort-old", "1999-03-01", 8.4)
			f.seedSortAlbum(t, libraryID, "sort-new", "2024-06-15", 6.1)
			f.seedSortAlbum(t, libraryID, "sort-blank", "", 0)

			got := f.listedTitles(t, "/api/music?library_id="+libraryID.String()+"&"+tc.query)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listing order is %v, want %v", got, tc.want)
			}
		})
	}
}
