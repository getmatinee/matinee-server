// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests where an entry whose files are gone still shows, which is only in the collections a person built

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func (f *authzFixture) markMediaMissing(t *testing.T, mediaID uuid.UUID) {
	t.Helper()
	f.exec(`UPDATE media SET missing_since = NOW() WHERE id = $1`, mediaID)
}

func TestMissingEntriesLeaveListingsButKeepCollections(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	present := f.seedMedia(t, library, "movie")
	gone := f.seedMedia(t, library, "movie")
	f.seedFile(t, present, 1)
	f.seedFile(t, gone, 1)
	f.markMediaMissing(t, gone)

	listing := f.fetchEntries(t, "/api/media?library_id="+library.String(), "media", f.viewerToken, false)
	if _, ok := listing[present.String()]; !ok {
		t.Error("the listing left out an item whose file is there")
	}
	if _, ok := listing[gone.String()]; ok {
		t.Error("the listing showed an item whose files are gone")
	}

	if recorder := f.do(t, http.MethodGet, "/api/media/"+gone.String(), "", f.viewerToken, false); recorder.Code != http.StatusNotFound {
		t.Errorf("the detail endpoint answered %d for an entry whose files are all gone, want 404", recorder.Code)
	}
	if recorder := f.do(t, http.MethodGet, "/api/media/"+present.String(), "", f.viewerToken, false); recorder.Code != http.StatusOK {
		t.Errorf("the detail endpoint answered %d for an entry whose file is there, want 200", recorder.Code)
	}

	listID := uuid.New()
	f.exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'missing-scratch')`, listID, f.viewer)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM user_lists WHERE id = $1`, listID) })
	for position, mediaID := range []uuid.UUID{present, gone} {
		f.exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, $3)`, listID, mediaID, position)
	}
	items := f.fetchEntries(t, "/api/lists/"+listID.String(), "items", f.viewerToken, false)
	if len(items) != 2 {
		t.Errorf("the list holds %d items, want both the present and the missing one", len(items))
	}
}

func TestMissingAlbumsStayInAPlaylist(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	album := f.seedAlbum(t, library, "")
	track := f.seedAlbumTrack(t, album, 1)
	f.markMediaMissing(t, album)
	playlist := f.seedPlaylist(t, f.viewer)
	f.addTrack(t, playlist, track, 0)

	recorder := f.do(t, http.MethodGet, "/api/playlists/"+playlist.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("the playlist answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var detail struct {
		Tracks []struct {
			MediaFileID string `json:"media_file_id"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode the playlist: %v", err)
	}
	if len(detail.Tracks) != 1 || detail.Tracks[0].MediaFileID != track.String() {
		t.Errorf("the playlist dropped the track of a missing album: %s", recorder.Body.String())
	}

	listing := f.fetchEntries(t, fmt.Sprintf("/api/media?library_id=%s&media_type=music", library), "media", f.viewerToken, false)
	if _, ok := listing[album.String()]; ok {
		t.Error("the music listing showed an album whose files are gone")
	}
	entry := entryOf(t, f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false), playlist)
	if count := countOf(t, entry, "track_count"); count != 1 {
		t.Errorf("the playlist counts %d tracks, want the missing one counted too", count)
	}
}

// Losing some files says nothing about what a person wanted removed, so only the gone files stop being playable
func TestAPartlyMissingEntryStaysReachableWhileItsGoneFileDoesNot(t *testing.T) {
	f := newAuthzFixture(t)
	series := f.seedMedia(t, f.seedLibrary(t, true), "tv_series")
	here := f.seedFile(t, series, 1)
	gone := f.seedFile(t, series, 2)
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, gone)

	if recorder := f.do(t, http.MethodGet, "/api/media/"+series.String(), "", f.viewerToken, false); recorder.Code != http.StatusOK {
		t.Errorf("the detail endpoint answered %d for an entry that kept a file, want 200", recorder.Code)
	}
	for _, tc := range []struct {
		name string
		file uuid.UUID
		want int
	}{
		{"a file that is there plays", here, http.StatusOK},
		{"a file that is gone does not", gone, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := f.playbackGet(t, f.server.getPlaybackMarkers, tc.file, false)
			if recorder.Code != tc.want {
				t.Fatalf("markers answered %d, want %d", recorder.Code, tc.want)
			}
		})
	}
}

// Every path that opens a file funnels through one lookup, so this covers direct play, sessions and sidecar subtitles
func TestAMissingFileHasNoPathToOpen(t *testing.T) {
	f := newAuthzFixture(t)
	media := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	file := f.seedFile(t, media, 1)
	if _, err := f.server.getMediaFilePath(file); err != nil {
		t.Fatalf("a file that is there has no path: %v", err)
	}
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, file)
	if path, err := f.server.getMediaFilePath(file); err == nil {
		t.Fatalf("a missing file resolved to %q, want no path at all", path)
	}
}

// Seasons are what a person deletes as a folder, so only losing all of one hides it
func TestASeasonGoesOnlyWhenNoEpisodeOfItCanBePlayed(t *testing.T) {
	f := newAuthzFixture(t)
	mediaID := f.seedMedia(t, f.seedLibrary(t, true), "tv_series")
	seriesID := uuid.New()
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID)
	files := make([]uuid.UUID, 4)
	for i := range files {
		files[i] = f.seedFile(t, mediaID, i+1)
	}
	for season, indexes := range [][]int{{0, 1}, {2, 3}} {
		seasonID := uuid.New()
		f.exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, $3)`, seasonID, seriesID, season+1)
		for episode, index := range indexes {
			f.exec(`INSERT INTO tv_episodes (season_id, episode_number, media_file_id) VALUES ($1, $2, $3)`,
				seasonID, episode+1, files[index])
		}
	}
	seasonNumbers := func() []float64 {
		recorder := f.do(t, http.MethodGet, "/api/tv/"+mediaID.String()+"/seasons", "", f.viewerToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("seasons answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var body []struct {
			SeasonNumber float64 `json:"season_number"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var numbers []float64
		for _, season := range body {
			numbers = append(numbers, season.SeasonNumber)
		}
		return numbers
	}

	if got := seasonNumbers(); len(got) != 2 {
		t.Fatalf("seasons = %v, want both while every file is there", got)
	}
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, files[2])
	if got := seasonNumbers(); len(got) != 2 {
		t.Fatalf("seasons = %v, want the season that kept an episode", got)
	}
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, files[3])
	if got := seasonNumbers(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("seasons = %v, want only the season that can still be played", got)
	}
	for _, tc := range []struct {
		season int
		status int
	}{{1, http.StatusOK}, {2, http.StatusNotFound}} {
		recorder := f.do(t, http.MethodGet, fmt.Sprintf("/api/tv/%s/seasons/%d/episodes", mediaID, tc.season), "", f.viewerToken, false)
		if recorder.Code != tc.status {
			t.Errorf("season %d detail returned %d, want %d", tc.season, recorder.Code, tc.status)
		}
	}
}

// Collections keep their entries but must flag the gone ones, or a client queues a dead file
func TestCollectionsSayWhichEntriesAreGone(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	album := f.seedAlbum(t, library, "")
	here := f.seedAlbumTrack(t, album, 1)
	gone := f.seedAlbumTrack(t, album, 2)
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, gone)
	playlist := f.seedPlaylist(t, f.viewer)
	f.addTrack(t, playlist, here, 0)
	f.addTrack(t, playlist, gone, 1)

	recorder := f.do(t, http.MethodGet, "/api/playlists/"+playlist.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("the playlist answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var detail struct {
		Tracks []struct {
			MediaFileID string `json:"media_file_id"`
			Unavailable bool   `json:"unavailable"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Tracks) != 2 {
		t.Fatalf("the playlist holds %d tracks, want both", len(detail.Tracks))
	}
	for _, track := range detail.Tracks {
		if want := track.MediaFileID == gone.String(); track.Unavailable != want {
			t.Errorf("track %s reports unavailable=%t, want %t", track.MediaFileID, track.Unavailable, want)
		}
	}

	listID := uuid.New()
	f.exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'gone-scratch')`, listID, f.viewer)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM user_lists WHERE id = $1`, listID) })
	f.exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, 0)`, listID, album)
	f.markMediaMissing(t, album)
	items := f.fetchEntries(t, "/api/lists/"+listID.String(), "items", f.viewerToken, false)
	entry := entryOf(t, items, album)
	var unavailable bool
	if raw, ok := entry["unavailable"]; ok {
		if err := json.Unmarshal(raw, &unavailable); err != nil {
			t.Fatal(err)
		}
	}
	if !unavailable {
		t.Error("a list entry whose files are gone does not say so")
	}
}
