// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the post-scan pass that asks the providers again for episodes without a title or overview

package scanner

import (
	"context"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// TMDB has no overview for many episodes, so without the backoff every scan would ask for them and rewrite their NFOs
func TestAScanAsksForAnIncompleteEpisodeOncePerBackoff(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	handed := 0
	r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) { handed++ }
	path := "tv/Show/Season 1/Show - S01E01.mkv"
	touch(t, root, path)
	series, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 1399 WHERE id = $1`, series); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, series, path); err != nil {
		t.Fatal(err)
	}
	seedSeason(t, r, seriesID, 1, path)
	logf := jobLogger(func(string, string) {})
	scanBackoff := func() time.Time { return time.Now().Add(-metadataRetryBackoff) }

	r.healIncompleteEpisodes(context.Background(), library, logf, scanBackoff())
	if handed != 1 {
		t.Fatalf("the first scan handed the episode over %d times, want 1", handed)
	}
	r.healIncompleteEpisodes(context.Background(), library, logf, scanBackoff())
	if handed != 1 {
		t.Errorf("a second scan within the backoff asked again, %d hand-overs", handed)
	}
	r.healIncompleteEpisodes(context.Background(), library, logf, time.Time{})
	if handed != 2 {
		t.Errorf("a manual refresh skipped the episode, %d hand-overs", handed)
	}
}

// Locks guard what was curated, and an episode copied in later holds nothing anybody curated
func TestALockedSeriesStillHasItsEmptyEpisodesFilled(t *testing.T) {
	for _, tc := range []struct {
		name string
		ask  func(ctx context.Context, r *Scanner, library *models.Library, series uuid.UUID, episode pendingEpisodeFetch)
	}{
		{"the scan that finds the episode asks for it", func(ctx context.Context, r *Scanner, library *models.Library, series uuid.UUID, episode pendingEpisodeFetch) {
			r.fetchScannedEpisodeMetadata(ctx, library, series, []pendingEpisodeFetch{episode})
		}},
		{"a later scan heals it", func(ctx context.Context, r *Scanner, library *models.Library, _ uuid.UUID, _ pendingEpisodeFetch) {
			r.healIncompleteEpisodes(ctx, library, jobLogger(func(string, string) {}), time.Time{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "tv")
			r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
				return models.MetadataSettings{ProviderPriority: []string{"tmdb"}}
			}
			r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
			// The provider is asked right after this step, so the run is stopped here instead of going online
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reached := 0
			r.deps.NewMetadataApplyContext = func(ctx context.Context, settings models.MetadataSettings) metadata.ApplyContext {
				reached++
				cancel()
				return metadata.ApplyContext{Context: ctx}
			}
			path := "tv/Show/Season 1/Show - S01E01.mkv"
			touch(t, root, path)
			series, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
			if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 1399, metadata_locked = TRUE WHERE id = $1`, series); err != nil {
				t.Fatal(err)
			}
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, series, path); err != nil {
				t.Fatal(err)
			}
			seasonID := seedSeason(t, r, seriesID, 1, path)
			var episode pendingEpisodeFetch
			if err := r.deps.DB.QueryRow(`SELECT id FROM tv_episodes WHERE season_id = $1`, seasonID).Scan(&episode.episodeID); err != nil {
				t.Fatal(err)
			}
			episode.seasonNumber, episode.episodeNumber, episode.episodePath = 1, 1, root+"/"+path

			tc.ask(ctx, r, library, series, episode)
			if reached != 1 {
				t.Errorf("the provider step was reached %d times for a locked series, want 1", reached)
			}
		})
	}
}
