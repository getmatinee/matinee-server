// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the ghost tracks a music scan turns back into playlist entries

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

func TestAScanTurnsMatchedGhostsIntoTracksAtTheirPlace(t *testing.T) {
	f := newAuthzFixture(t)
	music := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, music)
	albumID := f.seedAlbum(t, music, "")
	f.exec(`UPDATE media SET title = 'Covers' WHERE id = $1`, albumID)
	fileID := f.seedAlbumTrack(t, albumID, 1)
	playlistID := f.seedPlaylist(t, f.viewer)
	ghost := func(title, external string, position int) uuid.UUID {
		id := uuid.New()
		f.exec(`INSERT INTO playlist_ghost_tracks (id, playlist_id, title, artist, album, source, external_id, position, duration_seconds)
		        VALUES ($1, $2, $3, 'Covers Artist', 'Covers', 'spotify', $4, $5, 200)`, id, playlistID, title, external, position)
		return id
	}
	found := ghost("Covers Track 1", "sp-1", 4)
	stillMissing := ghost("Covers Track 9", "sp-9", 5)

	f.server.rematchGhostTracks(context.Background(), music)

	recorder := f.do(t, http.MethodGet, "/api/playlists/"+playlistID.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("playlist answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Tracks []struct {
			MediaFileID string `json:"media_file_id"`
			Position    *int   `json:"position"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Tracks) != 1 || body.Tracks[0].MediaFileID != fileID.String() {
		t.Fatalf("playlist holds %+v, want the matched ghost's file only", body.Tracks)
	}
	if body.Tracks[0].Position == nil || *body.Tracks[0].Position != 4 {
		t.Errorf("track position = %v, want the ghost's place 4", body.Tracks[0].Position)
	}
	var source, external string
	if err := f.db.QueryRow(`SELECT source, external_id FROM playlist_tracks WHERE playlist_id = $1 AND media_file_id = $2`, playlistID, fileID).Scan(&source, &external); err != nil {
		t.Fatal(err)
	}
	if source != "spotify" || external != "sp-1" {
		t.Errorf("track keeps %s/%s, want the ghost's sync identity", source, external)
	}
	var remaining int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM playlist_ghost_tracks WHERE playlist_id = $1`, playlistID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Errorf("%d ghosts remain, want only the one nothing matches", remaining)
	}
	for _, id := range []uuid.UUID{found, stillMissing} {
		var n int
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM playlist_ghost_tracks WHERE id = $1`, id).Scan(&n)
		if (id == found) == (n == 1) {
			t.Errorf("ghost %s present = %v, want the matched one gone and the other kept", id, n == 1)
		}
	}
}

func TestAGhostStaysWhenItsOwnerCannotSeeTheFile(t *testing.T) {
	f := newAuthzFixture(t)
	hidden := f.seedLibrary(t, false)
	f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, hidden)
	albumID := f.seedAlbum(t, hidden, "")
	f.seedAlbumTrack(t, albumID, 1)
	playlistID := f.seedPlaylist(t, f.viewer)
	f.exec(`INSERT INTO playlist_ghost_tracks (playlist_id, title, artist, source, external_id, position)
	        VALUES ($1, 'Covers Track 1', 'Covers Artist', 'spotify', 'sp-1', 0)`, playlistID)

	f.server.rematchGhostTracks(context.Background(), hidden)

	var ghosts, tracks int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM playlist_ghost_tracks WHERE playlist_id = $1`, playlistID).Scan(&ghosts)
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1`, playlistID).Scan(&tracks)
	if ghosts != 1 || tracks != 0 {
		t.Errorf("ghosts %d tracks %d, want the ghost kept while the owner has no grant on the library", ghosts, tracks)
	}
}

// Backdates updated_at and hands back the stored value, so a later read can tell whether anything moved it
func (f *authzFixture) agePlaylist(t *testing.T, playlistID uuid.UUID) time.Time {
	t.Helper()
	f.exec(`UPDATE playlists SET updated_at = $2 WHERE id = $1`, playlistID, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC))
	return f.playlistStamp(t, playlistID)
}

func (f *authzFixture) playlistStamp(t *testing.T, playlistID uuid.UUID) time.Time {
	t.Helper()
	var stamp time.Time
	if err := f.db.QueryRow(`SELECT updated_at FROM playlists WHERE id = $1`, playlistID).Scan(&stamp); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	return stamp
}

func TestResolvingAGhostMovesOnlyTheStampOfItsPlaylist(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "resolved", true: "rolled back"}[fail], func(t *testing.T) {
			f := newAuthzFixture(t)
			music := f.seedLibrary(t, true)
			f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, music)
			albumID := f.seedAlbum(t, music, "")
			f.exec(`UPDATE media SET title = 'Covers' WHERE id = $1`, albumID)
			f.seedAlbumTrack(t, albumID, 1)
			matched, unmatched, empty := f.seedPlaylist(t, f.viewer), f.seedPlaylist(t, f.viewer), f.seedPlaylist(t, f.viewer)
			for playlistID, title := range map[uuid.UUID]string{matched: "Covers Track 1", unmatched: "Covers Track 9"} {
				f.exec(`INSERT INTO playlist_ghost_tracks (playlist_id, title, artist, album, source, external_id, position, duration_seconds)
				        VALUES ($1, $2, 'Covers Artist', 'Covers', 'spotify', $3, 0, 200)`, playlistID, title, uuid.NewString())
			}
			before := map[uuid.UUID]time.Time{}
			for _, id := range []uuid.UUID{matched, unmatched, empty} {
				before[id] = f.agePlaylist(t, id)
			}
			if fail {
				defer dbtest.FailWrites(t, f.db, "playlists", "UPDATE")()
			}

			f.server.rematchGhostTracks(context.Background(), music)

			want := map[uuid.UUID]bool{matched: !fail, unmatched: false, empty: false}
			for id, moves := range want {
				if moved := !f.playlistStamp(t, id).Equal(before[id]); moved != moves {
					t.Errorf("playlist %s updated_at moved = %v, want %v", id, moved, moves)
				}
			}
			var tracks int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1`, matched).Scan(&tracks); err != nil {
				t.Fatal(err)
			}
			if wantTracks := map[bool]int{false: 1, true: 0}[fail]; tracks != wantTracks {
				t.Errorf("the matched playlist holds %d tracks, want %d, so the entry and its stamp commit together", tracks, wantTracks)
			}
		})
	}
}

func TestTheSeriesDetailCarriesItsLibrary(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, libraryID, "tv_series")
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, uuid.New(), mediaID)

	recorder := f.do(t, http.MethodGet, "/api/tv/"+mediaID.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("series answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		LibraryID string `json:"library_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.LibraryID != libraryID.String() {
		t.Errorf("library_id = %q, want %s so the genre pills can link", body.LibraryID, libraryID)
	}
}
