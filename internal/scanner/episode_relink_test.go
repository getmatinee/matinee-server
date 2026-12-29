// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for relinking an episode to another file, which keeps the names a provider or an admin gave it

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestRelinkedEpisodeKeepsWhatAProviderOrAnAdminNamed(t *testing.T) {
	const newName = "tv/Show/Season 1/Show.S01E01.The.Filename.Title.1080p.WEB-DL.x264-GRP.mkv"
	cases := []struct {
		name         string
		storedTitle  string
		storedPlot   string
		nfo          string
		locked       bool
		wantTitle    string
		wantOverview string
	}{
		{name: "a filename never replaces a stored title", storedTitle: "Provider Title", storedPlot: "Provider plot",
			wantTitle: "Provider Title", wantOverview: "Provider plot"},
		{name: "a filename fills an empty title", storedTitle: "", storedPlot: "",
			wantTitle: "The Filename Title", wantOverview: ""},
		{name: "an nfo replaces the title and the overview", storedTitle: "Provider Title", storedPlot: "Provider plot",
			nfo: "<episodedetails><title>Nfo Title</title><plot>Nfo plot</plot></episodedetails>", wantTitle: "Nfo Title", wantOverview: "Nfo plot"},
		{name: "an nfo without a plot keeps the overview", storedTitle: "Provider Title", storedPlot: "Provider plot",
			nfo: "<episodedetails><title>Nfo Title</title></episodedetails>", wantTitle: "Nfo Title", wantOverview: "Provider plot"},
		{name: "a locked series keeps its title against an nfo", storedTitle: "Curated Title", storedPlot: "Curated plot", locked: true,
			nfo: "<episodedetails><title>Nfo Title</title><plot>Nfo plot</plot></episodedetails>", wantTitle: "Curated Title", wantOverview: "Curated plot"},
		{name: "a locked series still gets an empty title filled", storedTitle: "", storedPlot: "", locked: true,
			nfo: "<episodedetails><title>Nfo Title</title><plot>Nfo plot</plot></episodedetails>", wantTitle: "Nfo Title", wantOverview: "Nfo plot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubFFprobe(t)
			r, library, root := newFilesystemScanner(t, "tv")
			r.deps.AssetURLFromPath = func(string, string) *string { return nil }
			media, series := seedSeries(t, r, library, "Show", "tv/Show")
			old := "tv/Show/Season 1/Show - S01E01 - 720p.mkv"
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, media, old); err != nil {
				t.Fatal(err)
			}
			season := seedSeason(t, r, series, 1, old)
			if _, err := r.deps.DB.Exec(`UPDATE tv_episodes SET title = $2, overview = $3 WHERE season_id = $1`, season, tc.storedTitle, tc.storedPlot); err != nil {
				t.Fatal(err)
			}
			if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_locked = $2 WHERE id = $1`, media, tc.locked); err != nil {
				t.Fatal(err)
			}
			touch(t, root, newName)
			if tc.nfo != "" {
				nfo := filepath.Join(root, "tv/Show/Season 1/Show.S01E01.The.Filename.Title.1080p.WEB-DL.x264-GRP.nfo")
				if err := os.WriteFile(nfo, []byte(tc.nfo), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var pending []pendingEpisodeFetch
			if _, err := r.processTVSeason(context.Background(), library, "Show", series, media, 1, filepath.Join(root, "tv/Show/Season 1"), false, quietLogger(), map[string]knownMediaFile{}, &pending); err != nil {
				t.Fatalf("scan season: %v", err)
			}

			var title, overview, path string
			if err := r.deps.DB.QueryRow(`
				SELECT COALESCE(title, ''), COALESCE(overview, ''), file_path FROM tv_episodes WHERE season_id = $1 AND episode_number = 1
			`, season).Scan(&title, &overview, &path); err != nil {
				t.Fatal(err)
			}
			if path != newName {
				t.Fatalf("episode points at %q, want the new file", path)
			}
			if title != tc.wantTitle || overview != tc.wantOverview {
				t.Errorf("episode = (%q, %q), want (%q, %q)", title, overview, tc.wantTitle, tc.wantOverview)
			}
		})
	}
}

// Sorted listings put the companion before the video, and the pre-scan snapshot let it win every other scan
func TestAppleDoubleFileDoesNotStealTheEpisode(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "tv")
	library.Paths = []models.LibraryPath{{Path: "tv"}}
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
	touch(t, root, "tv/Show/Season 1/Show - S01E01 - Pilot.mkv")
	touch(t, root, "tv/Show/Season 1/._Show - S01E01 - Pilot.mkv")

	for scan := 1; scan <= 3; scan++ {
		if err := r.scanTVLibrary(context.Background(), library, quietLogger(), nil); err != nil {
			t.Fatalf("scan %d: %v", scan, err)
		}
		var path string
		if err := r.deps.DB.QueryRow(`SELECT file_path FROM tv_episodes WHERE episode_number = 1`).Scan(&path); err != nil {
			t.Fatalf("scan %d: %v", scan, err)
		}
		if path != "tv/Show/Season 1/Show - S01E01 - Pilot.mkv" {
			t.Errorf("after scan %d the episode points at %q", scan, path)
		}
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path LIKE '%/._%'`); n != 0 {
		t.Errorf("%d hidden companion files were indexed", n)
	}
}
