// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the per-library counts, sizes and preview coverage the library settings show

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

type libraryStatsBody struct {
	MediaCounts  map[string]int `json:"media_counts"`
	Episodes     int            `json:"episodes"`
	Files        int            `json:"files"`
	MissingFiles int            `json:"missing_files"`
	MediaBytes   int64          `json:"media_bytes"`
	Trickplay    struct {
		Enabled  bool  `json:"enabled"`
		Eligible int   `json:"eligible"`
		Ready    int   `json:"ready"`
		Bytes    int64 `json:"bytes"`
	} `json:"trickplay"`
}

func TestLibraryStatsCountPerType(t *testing.T) {
	f, root := newPregenFixture(t)
	stats := func(library uuid.UUID) libraryStatsBody {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/libraries/"+library.String()+"/stats", "", f.adminToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("stats answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var body libraryStatsBody
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	films := f.seedLibrary(t, true)
	watched := seedPregenVideo(t, f, root, films, 1)
	missing := seedPregenVideo(t, f, root, films, 2)
	f.exec(`UPDATE media_files SET file_size = 1000 WHERE id IN ($1, $2)`, watched, missing)
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, missing)
	writeTrickplaySet(t, f.server.trickplayBaseDir(), watched)
	f.server.recordTrickplaySet(watched, 512)
	writeTrickplaySet(t, f.server.trickplayBaseDir(), missing)
	got := stats(films)
	if got.MediaCounts["movie"] != 2 || got.Files != 2 || got.MissingFiles != 1 || got.MediaBytes != 2000 {
		t.Errorf("film library = %+v, want 2 movies in 2 files of 2000 bytes with 1 missing", got)
	}
	if !got.Trickplay.Enabled || got.Trickplay.Eligible != 2 || got.Trickplay.Ready != 1 || got.Trickplay.Bytes != 512 {
		t.Errorf("film previews = %+v, want the 1 indexed set of 2 files with its 512 bytes", got.Trickplay)
	}

	shows := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'tv' WHERE id = $1`, shows)
	f.seedEpisodes(t, shows)
	got = stats(shows)
	if got.MediaCounts["tv_series"] != 1 || got.Episodes != 2 || got.Files != 2 {
		t.Errorf("tv library = %+v, want 1 series with 2 episodes", got)
	}

	music := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, music)
	album := f.seedMedia(t, music, "music")
	for track := 1; track <= 3; track++ {
		f.seedFile(t, album, track)
	}
	got = stats(music)
	if got.MediaCounts["music"] != 1 || got.Files != 3 || got.Episodes != 0 || got.Trickplay.Enabled {
		t.Errorf("music library = %+v, want 1 album of 3 tracks without previews", got)
	}
}
