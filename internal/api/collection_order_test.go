// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for reordering lists and playlists

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (f *authzFixture) listOrder(t *testing.T, listID uuid.UUID) string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT m.title, i.position FROM user_list_items i JOIN media m ON m.id = i.media_id
		WHERE i.list_id = $1 ORDER BY i.position, i.added_at`, listID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var titles []string
	for place := 0; rows.Next(); place++ {
		var title string
		var position int
		if err := rows.Scan(&title, &position); err != nil {
			t.Fatal(err)
		}
		if position != place {
			t.Errorf("%s is stored at position %d, want places without gaps or ties", title, position)
		}
		titles = append(titles, title)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(titles, " ")
}

func quoted(ids ...uuid.UUID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = `"` + id.String() + `"`
	}
	return strings.Join(parts, ",")
}

func TestTheOwnerOrdersAListAndHiddenEntriesKeepTheirPlace(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.viewer)
	granted, blocked := f.seedLibrary(t, true), f.seedLibrary(t, false)
	titled := func(libraryID uuid.UUID, title string) uuid.UUID {
		id := f.seedPosterMedia(t, libraryID, "movie", "", 0)
		f.exec(`UPDATE media SET title = $2 WHERE id = $1`, id, title)
		return id
	}
	a, hidden, b, c := titled(granted, "A"), titled(blocked, "Hidden"), titled(granted, "B"), titled(granted, "C")
	for position, id := range []uuid.UUID{a, hidden, b, c} {
		f.addListItem(t, listID, id, position*5)
	}
	path := "/api/lists/" + listID.String() + "/order"
	put := func(token string, ids ...uuid.UUID) int {
		t.Helper()
		return f.do(t, http.MethodPut, path, `{"media_ids":[`+quoted(ids...)+`]}`, token, false).Code
	}
	stamp := func() string {
		t.Helper()
		var updated string
		if err := f.db.QueryRow(`SELECT CAST(updated_at AS TEXT) FROM user_lists WHERE id = $1`, listID).Scan(&updated); err != nil {
			t.Fatal(err)
		}
		return updated
	}
	f.exec(`UPDATE user_lists SET updated_at = '2001-01-01 00:00:00' WHERE id = $1`, listID)
	aged := stamp()

	if code := put(f.viewerToken, a, b, c); code != http.StatusOK {
		t.Fatalf("the order the entries already stand in answered %d", code)
	}
	if stamp() != aged {
		t.Error("an order that changes nothing moved the stamp of the list")
	}
	if code := put(f.viewerToken, c, b, a); code != http.StatusOK {
		t.Fatalf("the owner's reorder answered %d", code)
	}
	if got := f.listOrder(t, listID); got != "C Hidden B A" {
		t.Errorf("order = %q, want the three visible entries reversed around the hidden one", got)
	}
	if stamp() == aged {
		t.Error("a reorder left the stamp of the list where it was")
	}

	refused := []struct {
		name string
		code int
		want int
	}{
		{"another account", put(f.adminToken, a, b, c), http.StatusNotFound},
		{"an entry the list does not hold", put(f.viewerToken, a, uuid.New()), http.StatusBadRequest},
		{"an entry named twice", put(f.viewerToken, a, b, a), http.StatusBadRequest},
		{"text that is no id", f.do(t, http.MethodPut, path, `{"media_ids":["first"]}`, f.viewerToken, false).Code, http.StatusBadRequest},
	}
	for _, r := range refused {
		if r.code != r.want {
			t.Errorf("%s answered %d, want %d", r.name, r.code, r.want)
		}
	}
	if got := f.listOrder(t, listID); got != "C Hidden B A" {
		t.Errorf("a refused reorder changed the order to %q", got)
	}
}

func (f *authzFixture) readsAsSynced(t *testing.T, playlistPath string) bool {
	t.Helper()
	recorder := f.do(t, http.MethodGet, playlistPath, "", f.viewerToken, false)
	var body struct {
		Playlist struct {
			Synced bool `json:"synced"`
		} `json:"playlist"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", playlistPath, err)
	}
	return body.Playlist.Synced
}

func (f *authzFixture) playlistOrder(t *testing.T, playlistID uuid.UUID) string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT label, position FROM (
			SELECT mf.title AS label, pt.position, 0 AS ghost, pt.added_at
			FROM playlist_tracks pt JOIN media_files mf ON mf.id = pt.media_file_id WHERE pt.playlist_id = $1
			UNION ALL
			SELECT title, position, 1, added_at FROM playlist_ghost_tracks WHERE playlist_id = $1
		) entries ORDER BY position, ghost, added_at`, playlistID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var labels []string
	for place := 0; rows.Next(); place++ {
		var label string
		var position int
		if err := rows.Scan(&label, &position); err != nil {
			t.Fatal(err)
		}
		if position != place {
			t.Errorf("%s is stored at position %d, want places without gaps or ties", label, position)
		}
		labels = append(labels, label)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(labels, " ")
}

func TestTheOwnerOrdersAPlaylistWithItsGhosts(t *testing.T) {
	f := newAuthzFixture(t)
	playlistID := f.seedPlaylist(t, f.viewer)
	album := f.seedAlbum(t, f.seedLibrary(t, true), "")
	track := func(n int) uuid.UUID {
		id := f.seedAlbumTrack(t, album, n)
		f.exec(`UPDATE media_files SET title = $2 WHERE id = $1`, id, "T"+string(rune('0'+n)))
		return id
	}
	t1, t2, t3 := track(1), track(2), track(3)
	ghost := uuid.New()
	f.addTrack(t, playlistID, t1, 0)
	f.addTrack(t, playlistID, t2, 4)
	f.exec(`INSERT INTO playlist_ghost_tracks (id, playlist_id, position, title) VALUES ($1, $2, 4, 'Ghost')`, ghost, playlistID)
	f.addTrack(t, playlistID, t3, 9)
	path := "/api/playlists/" + playlistID.String()
	order := func(token, entries string) int {
		t.Helper()
		return f.do(t, http.MethodPut, path+"/order", `{"entries":[`+entries+`]}`, token, false).Code
	}
	entry := func(kind string, id uuid.UUID) string { return `{"` + kind + `":"` + id.String() + `"}` }
	aged := f.agePlaylist(t, playlistID)

	whole := strings.Join([]string{entry("ghost_id", ghost), entry("track_id", t3), entry("track_id", t1), entry("track_id", t2)}, ",")
	if code := order(f.viewerToken, whole); code != http.StatusOK {
		t.Fatalf("the owner's reorder answered %d", code)
	}
	if got := f.playlistOrder(t, playlistID); got != "Ghost T3 T1 T2" {
		t.Errorf("order = %q, want the ghost first and the tracks behind it as named", got)
	}
	if !f.playlistStamp(t, playlistID).After(aged) {
		t.Error("a reorder left the stamp of the playlist where it was")
	}

	refused := []struct {
		name    string
		token   string
		entries string
		want    int
	}{
		{"another account", f.adminToken, whole, http.StatusNotFound},
		{"an entry of both kinds", f.viewerToken, `{"track_id":"` + t1.String() + `","ghost_id":"` + ghost.String() + `"}`, http.StatusBadRequest},
		{"a ghost named as a track", f.viewerToken, entry("track_id", ghost), http.StatusBadRequest},
		{"an entry without an id", f.viewerToken, `{}`, http.StatusBadRequest},
	}
	for _, r := range refused {
		if code := order(r.token, r.entries); code != r.want {
			t.Errorf("%s answered %d, want %d", r.name, code, r.want)
		}
	}
	if got := f.playlistOrder(t, playlistID); got != "Ghost T3 T1 T2" {
		t.Errorf("a refused reorder changed the order to %q", got)
	}

	if f.readsAsSynced(t, path) {
		t.Error("a playlist made by hand reads as synced")
	}
}

// Sync plugins put every entry back on the position of its source on each run, so a manual order there would not last
func TestASyncedPlaylistKeepsTheOrderOfItsSource(t *testing.T) {
	cases := []struct {
		name string
		seed func(f *authzFixture, playlistID, trackID uuid.UUID)
	}{
		{"a track a plugin added", func(f *authzFixture, playlistID, trackID uuid.UUID) {
			f.exec(`UPDATE playlist_tracks SET source = 'spotify', external_id = 'x1' WHERE playlist_id = $1 AND media_file_id = $2`, playlistID, trackID)
		}},
		{"a ghost a plugin added", func(f *authzFixture, playlistID, _ uuid.UUID) {
			f.exec(`INSERT INTO playlist_ghost_tracks (playlist_id, position, title, source, external_id) VALUES ($1, 7, 'Missing', 'spotify', 'x2')`, playlistID)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			playlistID := f.seedPlaylist(t, f.viewer)
			album := f.seedAlbum(t, f.seedLibrary(t, true), "")
			first, second := f.seedAlbumTrack(t, album, 1), f.seedAlbumTrack(t, album, 2)
			f.addTrack(t, playlistID, first, 0)
			f.addTrack(t, playlistID, second, 1)
			c.seed(f, playlistID, first)
			path := "/api/playlists/" + playlistID.String()
			body := `{"entries":[{"track_id":"` + second.String() + `"},{"track_id":"` + first.String() + `"}]}`
			if code := f.do(t, http.MethodPut, path+"/order", body, f.viewerToken, false).Code; code != http.StatusConflict {
				t.Errorf("reordering answered %d, want 409", code)
			}
			var position int
			if err := f.db.QueryRow(`SELECT position FROM playlist_tracks WHERE playlist_id = $1 AND media_file_id = $2`, playlistID, first).Scan(&position); err != nil || position != 0 {
				t.Errorf("the first track moved to %d: %v", position, err)
			}
			if !f.readsAsSynced(t, path) {
				t.Error("the playlist does not read as synced, so a client would offer the reorder")
			}
		})
	}
}
