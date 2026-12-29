// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for scans that find nothing new

package scanner

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestAScanThatFindsNothingNewLeavesSeasonAndSeriesRowsAlone(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	touch(t, root, "tv/Show/Season 1/Show - S01E01.mkv")
	touch(t, root, "tv/Show/Season 1/Show - S01E02.mkv")
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	scan := func() {
		t.Helper()
		var pending []pendingEpisodeFetch
		if _, err := r.processTVSeason(context.Background(), library, "Show", seriesID, mediaID, 1, filepath.Join(root, "tv/Show/Season 1"), false, jobLogger(func(string, string) {}), r.loadKnownFiles(library.ID), &pending); err != nil {
			t.Fatalf("season scan: %v", err)
		}
		if err := refreshSeriesTotals(r.deps.DB, seriesID); err != nil {
			t.Fatalf("series totals: %v", err)
		}
	}
	long := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	backdate := func() {
		t.Helper()
		for _, table := range []string{"tv_seasons", "tv_series"} {
			if _, err := r.deps.DB.Exec(`UPDATE `+table+` SET updated_at = $1`, long); err != nil {
				t.Fatalf("backdate %s: %v", table, err)
			}
		}
	}
	state := func() (seasonCount, seriesEpisodes int, seasonWritten, seriesWritten bool) {
		t.Helper()
		var seasonAt, seriesAt time.Time
		if err := r.deps.DB.QueryRow(`SELECT episode_count, updated_at FROM tv_seasons WHERE series_id = $1`, seriesID).Scan(&seasonCount, &seasonAt); err != nil {
			t.Fatalf("read season: %v", err)
		}
		if err := r.deps.DB.QueryRow(`SELECT total_episodes, updated_at FROM tv_series WHERE id = $1`, seriesID).Scan(&seriesEpisodes, &seriesAt); err != nil {
			t.Fatalf("read series: %v", err)
		}
		return seasonCount, seriesEpisodes, !seasonAt.Equal(long), !seriesAt.Equal(long)
	}

	scan()
	if season, series, _, _ := state(); season != 2 || series != 2 {
		t.Fatalf("first scan counted %d in the season and %d in the series, want 2 and 2", season, series)
	}
	backdate()
	scan()
	if _, _, seasonWritten, seriesWritten := state(); seasonWritten || seriesWritten {
		t.Errorf("an unchanged scan wrote the season (%v) or the series (%v) row", seasonWritten, seriesWritten)
	}

	touch(t, root, "tv/Show/Season 1/Show - S01E03.mkv")
	scan()
	season, series, seasonWritten, seriesWritten := state()
	if season != 3 || series != 3 || !seasonWritten || !seriesWritten {
		t.Errorf("after a new episode the season holds %d and the series %d (written %v, %v), want 3 and 3, both written", season, series, seasonWritten, seriesWritten)
	}
}
