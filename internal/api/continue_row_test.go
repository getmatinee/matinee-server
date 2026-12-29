// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the library setting that keeps a library out of the continue row

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Every client reads the row from the server, so the setting has to hold there and not only in the web app
func TestTheContinueRowFollowsTheLibrarySetting(t *testing.T) {
	f := newAuthzFixture(t)
	seed := func(libraryType, mediaType, advanced string) uuid.UUID {
		library := f.seedLibrary(t, true)
		f.exec(`UPDATE libraries SET library_type = $2, advanced_settings = $3 WHERE id = $1`, library, libraryType, advanced)
		media := f.seedMedia(t, library, mediaType)
		file := f.seedFile(t, media, 1)
		f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at)
			VALUES ($1, $2, 600, FALSE, NOW())`, f.viewer, file)
		return media
	}
	musicDefault := seed("music", "music", `{}`)
	musicOptedIn := seed("music", "music", `{"show_in_continue": true}`)
	movieOptedOut := seed("movie", "movie", `{"show_in_continue": false}`)
	movieDefault := seed("movie", "movie", `{}`)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/recent", nil)
	c.Set("user_id", f.viewer.String())
	f.server.getRecentPlayback(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var items []struct {
		MediaID string `json:"media_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	shown := map[string]bool{}
	for _, item := range items {
		shown[item.MediaID] = true
	}
	for media, want := range map[uuid.UUID]bool{musicDefault: false, musicOptedIn: true, movieOptedOut: false, movieDefault: true} {
		if shown[media.String()] != want {
			t.Errorf("media %s shown = %v, want %v", media, shown[media.String()], want)
		}
	}
}

// The TV home hero shows a blurred poster for an item that names no backdrop, so the row has to carry the one the title has
func TestTheContinueRowCarriesTheBackdrop(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'movie' WHERE id = $1`, library)
	seed := func(backdrop any) uuid.UUID {
		media := f.seedMedia(t, library, "movie")
		f.exec(`UPDATE media SET poster_url = '/poster.jpg', backdrop_url = $2 WHERE id = $1`, media, backdrop)
		f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at)
			VALUES ($1, $2, 600, FALSE, NOW())`, f.viewer, f.seedFile(t, media, 1))
		return media
	}
	cases := []struct {
		name     string
		media    uuid.UUID
		backdrop string
		named    bool
	}{
		{"a title with a backdrop names it", seed("/backdrop.jpg"), "/backdrop.jpg", true},
		{"a title without one leaves the field out", seed(nil), "", false},
		{"an empty backdrop is left out as well", seed(""), "", false},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/recent", nil)
	c.Set("user_id", f.viewer.String())
	f.server.getRecentPlayback(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	byMedia := map[string]map[string]any{}
	for _, item := range items {
		byMedia[item["media_id"].(string)] = item
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item, ok := byMedia[tc.media.String()]
			if !ok {
				t.Fatalf("media %s is missing from the row", tc.media)
			}
			backdrop, named := item["backdrop_url"]
			if named != tc.named || (named && backdrop != tc.backdrop) {
				t.Errorf("backdrop_url = %v, present %v, want %q, present %v", backdrop, named, tc.backdrop, tc.named)
			}
			if item["poster_url"] != "/poster.jpg" {
				t.Errorf("poster_url = %v, want the poster next to the backdrop", item["poster_url"])
			}
		})
	}
}

func (f *playbackFixture) continueRow(t *testing.T) map[string]bool {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/recent", nil)
	c.Set("user_id", f.userID.String())
	f.server.getRecentPlayback(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var items []struct {
		MediaID string `json:"media_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	shown := map[string]bool{}
	for _, item := range items {
		shown[item.MediaID] = true
	}
	return shown
}

func (f *playbackFixture) hide(t *testing.T, mediaID string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/playback/recent/"+mediaID, nil)
	c.Params = gin.Params{{Key: "media_id", Value: mediaID}}
	c.Set("user_id", f.userID.String())
	f.server.hideFromContinue(c)
	c.Writer.WriteHeaderNow()
	return recorder.Code
}

// Removing is not marking watched, so the resume point survives and the next play brings the entry back
func TestRemovingFromContinueKeepsProgressUntilTheNextPlay(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	if status := f.report(t, false, 600); status != "updated" {
		t.Fatalf("first report = %q", status)
	}
	if recorder := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{
		MediaFileID: f.fileID.String(), CurrentTimeSeconds: 600, Paused: true, Stopped: true,
	}, false); recorder.Code != http.StatusOK {
		t.Fatalf("stop answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if !f.continueRow(t)[f.mediaID.String()] {
		t.Fatal("a title stopped halfway is missing from Continue watching")
	}

	if code := f.hide(t, f.mediaID.String()); code != http.StatusNoContent {
		t.Fatalf("hide answered %d", code)
	}
	if f.continueRow(t)[f.mediaID.String()] {
		t.Error("the removed title is still in Continue watching")
	}
	if row := f.state(t); row.position != 600 || f.watchedFlag(t) {
		t.Errorf("removing changed the progress to %v seconds, watched %v", row.position, f.watchedFlag(t))
	}

	f.exec(`UPDATE continue_hidden SET hidden_at = $3 WHERE user_id = $1 AND media_id = $2`,
		f.userID, f.mediaID, time.Now().UTC().Add(-time.Minute))
	if status := f.report(t, false, 610); status != "updated" {
		t.Fatalf("second report = %q", status)
	}
	if !f.continueRow(t)[f.mediaID.String()] {
		t.Error("playing the title again did not bring it back to Continue watching")
	}
}

func TestRemovingFromContinueNeedsAccessToTheTitle(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	foreign := f.ungrantedFile(t, "movie")
	var foreignMedia string
	if err := f.db.QueryRow(`SELECT CAST(media_id AS TEXT) FROM media_files WHERE id = $1`, foreign).Scan(&foreignMedia); err != nil {
		t.Fatal(err)
	}
	if code := f.hide(t, foreignMedia); code != http.StatusNotFound {
		t.Errorf("hiding a title in an ungranted library answered %d, want 404", code)
	}
	if code := f.hide(t, "not-a-uuid"); code != http.StatusBadRequest {
		t.Errorf("hiding a malformed id answered %d, want 400", code)
	}
}
