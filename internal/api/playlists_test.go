// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the playlist endpoints, from the shared track columns and mosaic covers to the manual cover override

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

// An empty poster leaves the column NULL
func (f *authzFixture) seedAlbum(t *testing.T, libraryID uuid.UUID, poster string) uuid.UUID {
	t.Helper()
	albumID := f.seedMedia(t, libraryID, "music")
	f.exec(`UPDATE media SET poster_url = NULLIF($2, '') WHERE id = $1`, albumID, poster)
	return albumID
}

// Tags the track with the artist, disc and ReplayGain values the shared track response must carry
func (f *authzFixture) seedAlbumTrack(t *testing.T, albumID uuid.UUID, n int) uuid.UUID {
	t.Helper()
	fileID := uuid.New()
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, track_number, disc_number,
	            duration_seconds, replaygain_track_gain, replaygain_album_gain)
	        VALUES ($1, $2, $3, $4, 'Covers Artist', $5, 2, 200, -6.5, -7.25)`,
		fileID, albumID, fmt.Sprintf("music/%s-track%d.flac", albumID, n), fmt.Sprintf("Covers Track %d", n), n)
	return fileID
}

func (f *authzFixture) seedPlaylist(t *testing.T, owner uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO playlists (id, owner_id, name) VALUES ($1, $2, 'covers-scratch')`, id, owner)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM playlists WHERE id = $1`, id) })
	return id
}

func (f *authzFixture) addTrack(t *testing.T, playlistID, fileID uuid.UUID, position int) {
	t.Helper()
	f.exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id, position) VALUES ($1, $2, $3)`,
		playlistID, fileID, position)
}

// Returns the entries keyed by id with every field left raw, so absence can be asserted
func (f *authzFixture) fetchEntries(t *testing.T, path, key, token string, kids bool) map[string]map[string]json.RawMessage {
	t.Helper()
	recorder := f.do(t, http.MethodGet, path, "", token, kids)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", path, recorder.Code, recorder.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(body[key], &rows); err != nil {
		t.Fatalf("decode %s.%s: %v", path, key, err)
	}
	entries := map[string]map[string]json.RawMessage{}
	for _, entry := range rows {
		var id string
		if err := json.Unmarshal(entry["id"], &id); err != nil {
			t.Fatalf("decode entry id: %v", err)
		}
		entries[id] = entry
	}
	return entries
}

func entryOf(t *testing.T, entries map[string]map[string]json.RawMessage, id uuid.UUID) map[string]json.RawMessage {
	t.Helper()
	entry, ok := entries[id.String()]
	if !ok {
		t.Fatalf("the listing has no entry %s", id)
	}
	return entry
}

func countOf(t *testing.T, entry map[string]json.RawMessage, key string) int {
	t.Helper()
	var n int
	if err := json.Unmarshal(entry[key], &n); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return n
}

// Decodes an entry's cover_url, which is null while no override is set
func coverOf(t *testing.T, entry map[string]json.RawMessage) *string {
	t.Helper()
	var cover *string
	if err := json.Unmarshal(entry["cover_url"], &cover); err != nil {
		t.Fatalf("decode cover_url: %v", err)
	}
	return cover
}

// Also reports whether cover_urls is present, since the contract omits it when there are no candidates
func coverURLsOf(t *testing.T, entry map[string]json.RawMessage) ([]string, bool) {
	t.Helper()
	raw, ok := entry["cover_urls"]
	if !ok {
		return nil, false
	}
	var urls []string
	if err := json.Unmarshal(raw, &urls); err != nil {
		t.Fatalf("decode cover_urls: %v", err)
	}
	return urls, true
}

// Explicit false still clears the flag on both collection kinds
func TestUpdateWithoutPublicFlagKeepsIt(t *testing.T) {
	assertPublic := func(t *testing.T, f *authzFixture, table string, id uuid.UUID, want bool) {
		t.Helper()
		var got bool
		if err := f.db.QueryRow(`SELECT is_public FROM `+table+` WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatalf("read is_public: %v", err)
		}
		if got != want {
			t.Errorf("is_public is %v, want %v", got, want)
		}
	}
	cases := []struct {
		name       string
		table      string
		seed       func(t *testing.T, f *authzFixture) uuid.UUID
		basePath   string
		renameBody string
		clearBody  string
	}{
		{
			"playlist", "playlists",
			func(t *testing.T, f *authzFixture) uuid.UUID { return f.seedPlaylist(t, f.viewer) },
			"/api/playlists/", `{"name":"covers-scratch"}`, `{"name":"covers-scratch","is_public":false}`,
		},
		{
			"list", "user_lists",
			func(t *testing.T, f *authzFixture) uuid.UUID { return f.seedUserList(t, f.viewer) },
			"/api/lists/", `{"name":"covers-list"}`, `{"name":"covers-list","is_public":false}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			id := tc.seed(t, f)
			f.exec(`UPDATE `+tc.table+` SET is_public = TRUE WHERE id = $1`, id)
			path := tc.basePath + id.String()

			if rec := f.do(t, http.MethodPut, path, tc.renameBody, f.viewerToken, false); rec.Code != http.StatusOK {
				t.Fatalf("rename answered %d: %s", rec.Code, rec.Body.String())
			}
			assertPublic(t, f, tc.table, id, true)

			if rec := f.do(t, http.MethodPut, path, tc.clearBody, f.viewerToken, false); rec.Code != http.StatusOK {
				t.Fatalf("explicit clear answered %d: %s", rec.Code, rec.Body.String())
			}
			assertPublic(t, f, tc.table, id, false)
		})
	}
}

func TestPlaylistTracksKeepArtistDiscAndReplayGain(t *testing.T) {
	f := newAuthzFixture(t)
	album := f.seedAlbum(t, f.seedLibrary(t, true), "https://img.test/covers.jpg")
	playlistID := f.seedPlaylist(t, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, album, 1), 0)

	recorder := f.do(t, http.MethodGet, "/api/playlists/"+playlistID.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Tracks []MusicTrackResponse `json:"tracks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode playlist: %v", err)
	}
	if len(body.Tracks) != 1 {
		t.Fatalf("got %d tracks, want 1: %s", len(body.Tracks), recorder.Body.String())
	}
	track := body.Tracks[0]
	if track.Artist == nil || *track.Artist != "Covers Artist" {
		t.Errorf("the artist was dropped: %s", recorder.Body.String())
	}
	if track.DiscNumber == nil || *track.DiscNumber != 2 {
		t.Errorf("the disc number was dropped: %s", recorder.Body.String())
	}
	if track.ReplayGainTrack == nil || *track.ReplayGainTrack != -6.5 {
		t.Errorf("the track gain was dropped: %s", recorder.Body.String())
	}
	if track.ReplayGainAlbum == nil || *track.ReplayGainAlbum != -7.25 {
		t.Errorf("the album gain was dropped: %s", recorder.Body.String())
	}
}

func TestPlaylistCoverURLsRespectLibraryGrants(t *testing.T) {
	f := newAuthzFixture(t)
	ungrantedAlbum := f.seedAlbum(t, f.seedLibrary(t, false), "https://img.test/ungranted.jpg")
	grantedAlbum := f.seedAlbum(t, f.seedLibrary(t, true), "https://img.test/granted.jpg")
	playlistID := f.seedPlaylist(t, f.admin)
	f.exec(`INSERT INTO playlist_shares (playlist_id, user_id) VALUES ($1, $2)`, playlistID, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, ungrantedAlbum, 1), 0)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, grantedAlbum, 2), 1)

	entries := f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	urls, _ := coverURLsOf(t, entryOf(t, entries, playlistID))
	if want := []string{"https://img.test/granted.jpg"}; !slices.Equal(urls, want) {
		t.Errorf("a shared playlist leaks ungranted art: cover_urls are %v, want %v", urls, want)
	}
}

func TestPlaylistCoverURLsAreDistinctCappedAndOrdered(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	playlistID := f.seedPlaylist(t, f.viewer)

	bare := f.seedAlbum(t, libraryID, "")
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, bare, 1), 0)
	// The posters are deliberately not in alphabetical order, so the assertion can only pass on playlist order
	duplicated := f.seedAlbum(t, libraryID, "p-delta")
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, duplicated, 1), 1)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, duplicated, 2), 2)
	for i, poster := range []string{"p-alpha", "p-charlie", "p-bravo", "p-echo"} {
		f.addTrack(t, playlistID, f.seedAlbumTrack(t, f.seedAlbum(t, libraryID, poster), 1), 3+i)
	}

	entries := f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	urls, _ := coverURLsOf(t, entryOf(t, entries, playlistID))
	if want := []string{"p-delta", "p-alpha", "p-charlie", "p-bravo"}; !slices.Equal(urls, want) {
		t.Errorf("cover_urls are %v, want %v", urls, want)
	}
}

func TestPlaylistWithoutCoversOmitsCoverURLs(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	playlistID := f.seedPlaylist(t, f.viewer)
	bare := f.seedAlbum(t, libraryID, "")
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, bare, 1), 0)
	blank := f.seedAlbum(t, libraryID, "")
	f.exec(`UPDATE media SET poster_url = '' WHERE id = $1`, blank)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, blank, 1), 1)

	entries := f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	if raw, present := coverURLsOf(t, entryOf(t, entries, playlistID)); present {
		t.Errorf("cover_urls should be omitted without candidates, got %v", raw)
	}
}

func TestPlaylistTrackCountIsAccessFilteredButKeepsGhosts(t *testing.T) {
	f := newAuthzFixture(t)
	playlistID := f.seedPlaylist(t, f.admin)
	f.exec(`INSERT INTO playlist_shares (playlist_id, user_id) VALUES ($1, $2)`, playlistID, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, f.seedAlbum(t, f.seedLibrary(t, false), ""), 1), 0)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, f.seedAlbum(t, f.seedLibrary(t, true), ""), 1), 1)
	f.exec(`INSERT INTO playlist_ghost_tracks (playlist_id, title, position) VALUES ($1, 'Covers Ghost', 2)`, playlistID)

	entries := f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	if got := countOf(t, entryOf(t, entries, playlistID), "track_count"); got != 2 {
		t.Errorf("the viewer sees a track_count of %d, want 2: the granted track plus the ghost", got)
	}
	entries = f.fetchEntries(t, "/api/playlists", "playlists", f.adminToken, false)
	if got := countOf(t, entryOf(t, entries, playlistID), "track_count"); got != 3 {
		t.Errorf("the owner sees a track_count of %d, want the full 3", got)
	}
}

func TestPlaylistCoverOverrideRoundTrip(t *testing.T) {
	f := newAuthzFixture(t)
	album := f.seedAlbum(t, f.seedLibrary(t, true), "https://img.test/override.jpg")
	playlistID := f.seedPlaylist(t, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, album, 1), 0)
	path := "/api/playlists/" + playlistID.String()

	recorder := f.do(t, http.MethodPut, path,
		`{"name":"covers-scratch","cover_url":"https://img.test/override.jpg"}`, f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("setting the cover answered %d: %s", recorder.Code, recorder.Body.String())
	}
	entries := f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	if cover := coverOf(t, entryOf(t, entries, playlistID)); cover == nil || *cover != "https://img.test/override.jpg" {
		t.Errorf("the listing does not carry the override: %v", cover)
	}
	detail := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
	var body struct {
		Playlist playlistResponse `json:"playlist"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode playlist detail: %v", err)
	}
	if body.Playlist.CoverURL == nil || *body.Playlist.CoverURL != "https://img.test/override.jpg" {
		t.Errorf("the detail does not carry the override: %s", detail.Body.String())
	}

	recorder = f.do(t, http.MethodPut, path, `{"name":"covers-scratch"}`, f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("an update without cover_url answered %d: %s", recorder.Code, recorder.Body.String())
	}
	entries = f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	if cover := coverOf(t, entryOf(t, entries, playlistID)); cover == nil {
		t.Error("an update without cover_url dropped the override")
	}

	recorder = f.do(t, http.MethodPut, path, `{"name":"covers-scratch","cover_url":""}`, f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("clearing the cover answered %d: %s", recorder.Code, recorder.Body.String())
	}
	entries = f.fetchEntries(t, "/api/playlists", "playlists", f.viewerToken, false)
	if cover := coverOf(t, entryOf(t, entries, playlistID)); cover != nil {
		t.Errorf("clearing left cover_url at %q", *cover)
	}
}

func TestPlaylistCoverOverrideRejectsForeignPosters(t *testing.T) {
	f := newAuthzFixture(t)
	granted := f.seedLibrary(t, true)
	inPlaylist := f.seedAlbum(t, granted, "https://img.test/in-playlist.jpg")
	f.seedAlbum(t, granted, "https://img.test/outside.jpg")
	ungranted := f.seedAlbum(t, f.seedLibrary(t, false), "https://img.test/ungranted-cover.jpg")
	playlistID := f.seedPlaylist(t, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, inPlaylist, 1), 0)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, ungranted, 1), 1)

	cases := []struct{ name, cover string }{
		{"an arbitrary string", "https://evil.test/whatever.jpg"},
		{"a poster whose album has no track in the playlist", "https://img.test/outside.jpg"},
		{"a contained poster the caller cannot see", "https://img.test/ungranted-cover.jpg"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			recorder := f.do(t, http.MethodPut, "/api/playlists/"+playlistID.String(),
				fmt.Sprintf(`{"name":"covers-scratch","cover_url":%q}`, tc.cover), f.viewerToken, false)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("answered %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
		})
	}
	var stored *string
	if err := f.db.QueryRow(`SELECT cover_url FROM playlists WHERE id = $1`, playlistID).Scan(&stored); err != nil {
		t.Fatalf("read cover_url: %v", err)
	}
	if stored != nil {
		t.Errorf("a refused cover reached the table: %q", *stored)
	}
}

func TestPlaylistCoverOverrideIsOwnerOnly(t *testing.T) {
	f := newAuthzFixture(t)
	album := f.seedAlbum(t, f.seedLibrary(t, true), "https://img.test/shared-cover.jpg")
	playlistID := f.seedPlaylist(t, f.admin)
	f.exec(`INSERT INTO playlist_shares (playlist_id, user_id) VALUES ($1, $2)`, playlistID, f.viewer)
	f.addTrack(t, playlistID, f.seedAlbumTrack(t, album, 1), 0)

	recorder := f.do(t, http.MethodPut, "/api/playlists/"+playlistID.String(),
		`{"name":"covers-scratch","cover_url":"https://img.test/shared-cover.jpg"}`, f.viewerToken, false)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("a shared viewer answered %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
	}
	var stored *string
	if err := f.db.QueryRow(`SELECT cover_url FROM playlists WHERE id = $1`, playlistID).Scan(&stored); err != nil {
		t.Fatalf("read cover_url: %v", err)
	}
	if stored != nil {
		t.Errorf("a non-owner write reached the table: %q", *stored)
	}
}

func TestRemovingAGhostTrackMovesTheStampOnlyWithTheRemoval(t *testing.T) {
	cases := []struct {
		name      string
		target    func(own, other uuid.UUID) uuid.UUID
		failTable string
		failOp    string
		code      int
		removed   bool
	}{
		{"removing a held ghost moves it", func(own, _ uuid.UUID) uuid.UUID { return own }, "", "", http.StatusOK, true},
		{"removing an unknown ghost leaves it", func(uuid.UUID, uuid.UUID) uuid.UUID { return uuid.New() }, "", "", http.StatusOK, false},
		{"removing a ghost of another playlist leaves both", func(_, other uuid.UUID) uuid.UUID { return other }, "", "", http.StatusOK, false},
		{"a failed delete answers 500", func(own, _ uuid.UUID) uuid.UUID { return own }, "playlist_ghost_tracks", "DELETE", http.StatusInternalServerError, false},
		{"a failed stamp answers 500 and keeps the ghost", func(own, _ uuid.UUID) uuid.UUID { return own }, "playlists", "UPDATE", http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			playlistID, otherID := f.seedPlaylist(t, f.viewer), f.seedPlaylist(t, f.viewer)
			ghosts := map[uuid.UUID]uuid.UUID{}
			for _, id := range []uuid.UUID{playlistID, otherID} {
				ghosts[id] = uuid.New()
				f.exec(`INSERT INTO playlist_ghost_tracks (id, playlist_id, title, source, external_id) VALUES ($1, $2, 'Ghost', 'spotify', 'sp-1')`, ghosts[id], id)
			}
			before := map[uuid.UUID]time.Time{playlistID: f.agePlaylist(t, playlistID), otherID: f.agePlaylist(t, otherID)}
			if tc.failTable != "" {
				defer dbtest.FailWrites(t, f.db, tc.failTable, tc.failOp)()
			}

			path := "/api/playlists/" + playlistID.String() + "/ghost-tracks/" + tc.target(ghosts[playlistID], ghosts[otherID]).String()
			if rec := f.do(t, http.MethodDelete, path, "", f.viewerToken, false); rec.Code != tc.code {
				t.Fatalf("answered %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
			}
			for id, ghostID := range ghosts {
				var held bool
				if err := f.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM playlist_ghost_tracks WHERE id = $1)`, ghostID).Scan(&held); err != nil {
					t.Fatal(err)
				}
				removed := tc.removed && id == playlistID
				if held == removed {
					t.Errorf("ghost of playlist %s held = %v, want %v", id, held, !removed)
				}
				if moved := !f.playlistStamp(t, id).Equal(before[id]); moved != removed {
					t.Errorf("playlist %s updated_at moved = %v, want %v", id, moved, removed)
				}
			}
		})
	}
}
