// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Movies and series store their shared fields through one writer, so both kinds must land in the same columns

package metadata

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

func TestMoviesAndSeriesStoreTheSharedFieldsAlike(t *testing.T) {
	rating, votes, runtime := 7.5, 300, 95
	released := time.Date(2019, time.July, 4, 0, 0, 0, 0, time.UTC)
	imdb := "tt0000042"
	shared := TitleDetails{
		ID: "42", Title: "Stored Title", Overview: "Stored overview.", ReleaseDate: &released,
		Rating: &rating, RatingVotes: &votes, IMDBID: &imdb, Locked: true,
		Tagline: "A tagline",
	}
	cases := []struct {
		kind      string
		mediaType string
		apply     func(*ApplyContext, uuid.UUID, string) error
		duration  sql.NullInt64
	}{
		{"movie", "movie", func(c *ApplyContext, id uuid.UUID, dir string) error {
			return c.ApplyMovieDetails(id, dir+"/Stored Title.mkv", &MovieDetails{TitleDetails: shared, Runtime: &runtime}, "tmdb")
		}, sql.NullInt64{Int64: 95, Valid: true}},
		{"series", "tv_series", func(c *ApplyContext, id uuid.UUID, dir string) error {
			return c.ApplyTVDetails(id, dir, &TVDetails{TitleDetails: shared}, "tmdb")
		}, sql.NullInt64{}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			db := dbtest.Open(t)
			mediaID := uuid.New()
			if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Placeholder', $2)`, mediaID, tc.mediaType); err != nil {
				t.Fatal(err)
			}
			apply := &ApplyContext{Context: context.Background(), DB: db}
			if err := tc.apply(apply, mediaID, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			var title, overview, tagline, imdbID string
			var releaseDate time.Time
			var ratingAverage float64
			var ratingCount, tmdbID int
			var locked bool
			var duration sql.NullInt64
			if err := db.QueryRow(`SELECT title, overview, release_date, rating_average, rating_count, tagline, tmdb_id, imdb_id, metadata_locked, duration_minutes
				FROM media WHERE id = $1`, mediaID).Scan(&title, &overview, &releaseDate, &ratingAverage, &ratingCount, &tagline, &tmdbID, &imdbID, &locked, &duration); err != nil {
				t.Fatal(err)
			}
			if title != "Stored Title" || overview != "Stored overview." || !releaseDate.Equal(released) || ratingAverage != 7.5 || ratingCount != 300 || tagline != "A tagline" {
				t.Errorf("shared fields stored as %q %q %v %v %d %q", title, overview, releaseDate, ratingAverage, ratingCount, tagline)
			}
			if tmdbID != 42 || imdbID != imdb || !locked {
				t.Errorf("ids and lock stored as tmdb %d, imdb %q, locked %v", tmdbID, imdbID, locked)
			}
			if duration != tc.duration {
				t.Errorf("duration = %+v, want %+v", duration, tc.duration)
			}
		})
	}
}
