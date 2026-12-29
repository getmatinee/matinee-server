// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the one writer every episode fetch goes through, so scan and refresh agree on stored values, runtime and thumbnail name

package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

type episodeRow struct {
	title    string
	overview string
	runtime  int
	still    string
}

func seedEpisode(t *testing.T, ctx ApplyContext, title, overview string) uuid.UUID {
	t.Helper()
	libraryID, mediaID, seriesID, seasonID, episodeID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		if _, err := ctx.DB.Exec(query, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'ep-scratch', 'tv')`, libraryID)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Show', 'tv_series')`, mediaID, libraryID)
	exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID)
	exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)
	exec(`INSERT INTO tv_episodes (id, season_id, episode_number, title, overview) VALUES ($1, $2, 1, $3, $4)`,
		episodeID, seasonID, title, overview)
	t.Cleanup(func() {
		_, _ = ctx.DB.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = ctx.DB.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	return episodeID
}

func readEpisode(t *testing.T, ctx ApplyContext, episodeID uuid.UUID) episodeRow {
	t.Helper()
	var row episodeRow
	if err := ctx.DB.QueryRow(`
		SELECT COALESCE(title, ''), COALESCE(overview, ''), COALESCE(duration_minutes, 0), COALESCE(still_url, '')
		FROM tv_episodes WHERE id = $1
	`, episodeID).Scan(&row.title, &row.overview, &row.runtime, &row.still); err != nil {
		t.Fatalf("read episode: %v", err)
	}
	return row
}

func episodeDetails() *EpisodeDetails {
	air := time.Date(2022, 3, 18, 0, 0, 0, 0, time.UTC)
	runtime := 28
	return &EpisodeDetails{
		Name:          "Provider Title",
		Overview:      "Provider plot.",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		AirDate:       &air,
		Runtime:       &runtime,
	}
}

// The stored title usually came from the file name the viewer chose
func TestApplyEpisodeFillLeavesStoredValuesAlone(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	episodeID := seedEpisode(t, ctx, "Geburt", "")

	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", episodeDetails(), FillEpisodeGaps); err != nil {
		t.Fatalf("apply: %v", err)
	}

	row := readEpisode(t, ctx, episodeID)
	if row.title != "Geburt" {
		t.Errorf("title = %q, want the stored one kept", row.title)
	}
	if row.overview != "Provider plot." {
		t.Errorf("overview = %q, want the gap filled", row.overview)
	}
	if row.runtime != 28 {
		t.Errorf("duration_minutes = %d, want 28: the scan path is the one that used to record it", row.runtime)
	}
}

func TestApplyEpisodeReplaceOverwrites(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	episodeID := seedEpisode(t, ctx, "Geburt", "Old plot.")

	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", episodeDetails(), ReplaceEpisodeDetails); err != nil {
		t.Fatalf("apply: %v", err)
	}

	row := readEpisode(t, ctx, episodeID)
	if row.title != "Provider Title" {
		t.Errorf("title = %q, want the provider title", row.title)
	}
	if row.overview != "Provider plot." {
		t.Errorf("overview = %q, want the provider plot", row.overview)
	}
	if row.runtime != 28 {
		t.Errorf("duration_minutes = %d, want 28: the refresh path used to drop it", row.runtime)
	}
}

// Image-only actions carry no name
func TestApplyEpisodeKeepsTitleWhenDetailsCarryNone(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	episodeID := seedEpisode(t, ctx, "Geburt", "Stored plot.")

	details := &EpisodeDetails{SeasonNumber: 1, EpisodeNumber: 1}
	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", details, ReplaceEpisodeDetails); err != nil {
		t.Fatalf("apply: %v", err)
	}

	row := readEpisode(t, ctx, episodeID)
	if row.title != "Geburt" {
		t.Errorf("title = %q, want the stored title untouched", row.title)
	}
	if row.overview != "Stored plot." {
		t.Errorf("overview = %q, want the stored plot untouched", row.overview)
	}
}

func TestApplyEpisodeKeepsRuntimeWhenProviderHasNone(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	episodeID := seedEpisode(t, ctx, "Geburt", "Stored plot.")
	if _, err := ctx.DB.Exec(`UPDATE tv_episodes SET duration_minutes = 42 WHERE id = $1`, episodeID); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}

	details := episodeDetails()
	zero := 0
	details.Runtime = &zero
	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", details, ReplaceEpisodeDetails); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if row := readEpisode(t, ctx, episodeID); row.runtime != 42 {
		t.Errorf("duration_minutes = %d, want the stored 42 kept", row.runtime)
	}
}

// Nightly heals ask the provider about episodes it has nothing more for, which must not count as a change
func TestApplyEpisodeFillWithNothingNewLeavesTheRowUntouched(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	episodeID := seedEpisode(t, ctx, "Geburt", "")
	stamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ctx.DB.Exec(`UPDATE tv_episodes SET updated_at = $2 WHERE id = $1`, episodeID, stamp); err != nil {
		t.Fatal(err)
	}
	empty := &EpisodeDetails{SeasonNumber: 1, EpisodeNumber: 1}
	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", empty, FillEpisodeGaps); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var updated time.Time
	if err := ctx.DB.QueryRow(`SELECT updated_at FROM tv_episodes WHERE id = $1`, episodeID).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	if !updated.Equal(stamp) {
		t.Errorf("updated_at moved to %v although the provider had nothing to fill", updated)
	}
	if err := ctx.ApplyEpisodeDetails(episodeID, "/media/show/s01e01.mkv", episodeDetails(), FillEpisodeGaps); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := readEpisode(t, ctx, episodeID); got.overview != "Provider plot." {
		t.Errorf("the empty overview was not filled: %+v", got)
	}
}
