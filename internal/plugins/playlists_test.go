// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Database-backed tests for the playlist host API, its grant-scoped track search, sync-stamped writes and reconcile pass

package plugins

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

type playlistFixture struct {
	db           *sql.DB
	owner        uuid.UUID
	ownerName    string
	admin        uuid.UUID
	adminName    string
	grantedLib   uuid.UUID
	ungrantedLib uuid.UUID
	exec         func(query string, args ...any)
}

// Seeds a non-admin owner with a grant on one of two music libraries, plus an admin
func newPlaylistFixture(t *testing.T) *playlistFixture {
	t.Helper()
	db := dbtest.Open(t)
	f := &playlistFixture{db: db, owner: uuid.New(), admin: uuid.New()}
	f.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	f.ownerName = "plt-owner-" + f.owner.String()
	f.adminName = "plt-admin-" + f.admin.String()
	for _, account := range []struct {
		id      uuid.UUID
		name    string
		isAdmin bool
	}{{f.owner, f.ownerName, false}, {f.admin, f.adminName, true}} {
		id := account.id
		f.exec(`INSERT INTO users (id, username, email, password_hash, is_admin) VALUES ($1, $2, $3, 'x', $4)`,
			id, account.name, account.name+"@example.test", account.isAdmin)
		t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id = $1`, id) })
	}
	f.grantedLib = f.seedLibrary(t, true)
	f.ungrantedLib = f.seedLibrary(t, false)
	return f
}

func (f *playlistFixture) seedLibrary(t *testing.T, granted bool) uuid.UUID {
	t.Helper()
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'plt-scratch', 'music')`, libraryID)
	if granted {
		f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, f.owner)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	return libraryID
}

func (f *playlistFixture) seedTrack(t *testing.T, libraryID uuid.UUID, album, title, artist string) uuid.UUID {
	t.Helper()
	mediaID, fileID := uuid.New(), uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, $3, 'music')`,
		mediaID, libraryID, album)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist) VALUES ($1, $2, $3, $4, $5)`,
		fileID, mediaID, "music/"+fileID.String()+".flac", title, artist)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })
	return fileID
}

func (f *playlistFixture) seedPlaylist(t *testing.T) uuid.UUID {
	t.Helper()
	playlistID := uuid.New()
	f.exec(`INSERT INTO playlists (id, owner_id, name) VALUES ($1, $2, 'plt-scratch')`, playlistID, f.owner)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM playlists WHERE id = $1`, playlistID) })
	return playlistID
}

// Rows read as "position source external_id" keyed by file id, with NULLs as "-"
func (f *playlistFixture) playlistRows(t *testing.T, playlistID uuid.UUID) map[string]string {
	t.Helper()
	rows, err := f.db.Query(`
		SELECT media_file_id, position, COALESCE(source, '-'), COALESCE(external_id, '-')
		FROM playlist_tracks WHERE playlist_id = $1
	`, playlistID)
	if err != nil {
		t.Fatalf("read playlist: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var fileID, source, externalID string
		var position int
		if err := rows.Scan(&fileID, &position, &source, &externalID); err != nil {
			t.Fatalf("scan playlist row: %v", err)
		}
		out[fileID] = fmt.Sprintf("%d %s %s", position, source, externalID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read playlist: %v", err)
	}
	return out
}

func resultIDs(results []map[string]any) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r["media_file_id"].(string))
	}
	return out
}

func TestSearchTracksScopesToOwnerGrantsAndReturnsArtist(t *testing.T) {
	f := newPlaylistFixture(t)
	granted := f.seedTrack(t, f.grantedLib, "Dancing with the Dead", "Shut Your Mouth", "PAIN")
	hidden := f.seedTrack(t, f.ungrantedLib, "Club Rotation Vol.45", "Shut Your Mouth", "Bodyrox & Luciana")

	results, err := searchMusicTracks(f.db, "shut your mouth", "", f.ownerName)
	if err != nil {
		t.Fatalf("owner search: %v", err)
	}
	if ids := resultIDs(results); len(ids) != 1 || ids[0] != granted.String() {
		t.Fatalf("the owner search returned %v, want only the granted track %s", ids, granted)
	}
	if artist := results[0]["artist"]; artist != "PAIN" {
		t.Errorf("the granted track carries artist %v, want PAIN", artist)
	}

	for name, username := range map[string]string{"an admin owner": f.adminName, "no username": ""} {
		results, err := searchMusicTracks(f.db, "shut your mouth", "", username)
		if err != nil {
			t.Fatalf("%s search: %v", name, err)
		}
		found := map[string]bool{}
		for _, id := range resultIDs(results) {
			found[id] = true
		}
		if !found[granted.String()] || !found[hidden.String()] {
			t.Errorf("%s search returned %v, want both seeded tracks", name, resultIDs(results))
		}
	}

	if _, err := searchMusicTracks(f.db, "shut your mouth", "", "plt-nobody"); err == nil {
		t.Error("a search for an unknown username succeeded, want an error")
	}
}

func TestSearchTracksFindsTitlesAsWritten(t *testing.T) {
	f := newPlaylistFixture(t)
	fileID := f.seedTrack(t, f.grantedLib, "A Night at the Opera", "Don't Stop Me Now", "Queen")

	for _, query := range []string{"don't stop me", "Don't Stop Me Now", "QUEEN"} {
		results, err := searchMusicTracks(f.db, query, "", f.ownerName)
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		found := false
		for _, id := range resultIDs(results) {
			if id == fileID.String() {
				found = true
			}
		}
		if !found {
			t.Errorf("search %q missed the track, got %v", query, resultIDs(results))
		}
	}
}

func TestSearchTracksRanksExactTitleFirst(t *testing.T) {
	f := newPlaylistFixture(t)
	// Thirty near matches sorting ahead of the exact title would fill a 25-row window before it appeared
	for i := range 30 {
		f.seedTrack(t, f.grantedLib, "Toxicity", fmt.Sprintf("Aaa Angels Take %02d", i), "System of a Down")
	}
	exact := f.seedTrack(t, f.grantedLib, "Toxicity", "Angels", "System of a Down")

	results, err := searchMusicTracks(f.db, "angels", "System of a Down", f.ownerName)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) == 0 || results[0]["media_file_id"] != exact.String() {
		t.Fatalf("the exact title is not ranked first, got %v", resultIDs(results))
	}
}

func TestAddTrackUpsertsSyncIdentityAndReplacesStaleMatches(t *testing.T) {
	f := newPlaylistFixture(t)
	playlistID := f.seedPlaylist(t)
	fileA := f.seedTrack(t, f.grantedLib, "Album A", "Track A", "Artist A")
	fileB := f.seedTrack(t, f.grantedLib, "Album B", "Track B", "Artist B")
	fileC := f.seedTrack(t, f.grantedLib, "Album C", "Track C", "Artist C")

	sync := func(fileID uuid.UUID, externalID string, position int64) {
		t.Helper()
		if err := addPlaylistTrack(f.db, playlistID.String(), fileID.String(),
			map[string]any{"source": "spotify", "external_id": externalID, "position": position}); err != nil {
			t.Fatalf("addTrack %s: %v", externalID, err)
		}
	}

	sync(fileA, "sp1", 3)
	if got := f.playlistRows(t, playlistID)[fileA.String()]; got != "3 spotify sp1" {
		t.Fatalf("the sync write landed as %q, want \"3 spotify sp1\"", got)
	}

	// Re-sync moving the track must update the stored position
	sync(fileA, "sp1", 0)
	if got := f.playlistRows(t, playlistID)[fileA.String()]; got != "0 spotify sp1" {
		t.Fatalf("the re-sync left the row as %q, want \"0 spotify sp1\"", got)
	}

	sync(fileB, "sp1", 0)
	rows := f.playlistRows(t, playlistID)
	if _, stale := rows[fileA.String()]; stale {
		t.Error("the stale match survived the replace")
	}
	if got := rows[fileB.String()]; got != "0 spotify sp1" {
		t.Errorf("the replacement landed as %q, want \"0 spotify sp1\"", got)
	}

	// The two-argument form appends at the end, ignores duplicates and leaves the sync identity untouched
	if err := addPlaylistTrack(f.db, playlistID.String(), fileB.String(), nil); err != nil {
		t.Fatalf("legacy addTrack duplicate: %v", err)
	}
	if got := f.playlistRows(t, playlistID)[fileB.String()]; got != "0 spotify sp1" {
		t.Errorf("the legacy duplicate add changed the row to %q", got)
	}
	if err := addPlaylistTrack(f.db, playlistID.String(), fileC.String(), nil); err != nil {
		t.Fatalf("legacy addTrack: %v", err)
	}
	if got := f.playlistRows(t, playlistID)[fileC.String()]; got != "1 - -" {
		t.Errorf("the user add landed as %q, want \"1 - -\"", got)
	}
}

func TestReconcileRemovesOnlyStaleRowsOfItsSource(t *testing.T) {
	f := newPlaylistFixture(t)
	playlistID := f.seedPlaylist(t)
	seenFile := f.seedTrack(t, f.grantedLib, "Album A", "Track A", "Artist A")
	staleFile := f.seedTrack(t, f.grantedLib, "Album B", "Track B", "Artist B")
	userFile := f.seedTrack(t, f.grantedLib, "Album C", "Track C", "Artist C")
	otherFile := f.seedTrack(t, f.grantedLib, "Album D", "Track D", "Artist D")

	add := func(fileID uuid.UUID, opts map[string]any) {
		t.Helper()
		if err := addPlaylistTrack(f.db, playlistID.String(), fileID.String(), opts); err != nil {
			t.Fatalf("seed row: %v", err)
		}
	}
	add(seenFile, map[string]any{"source": "spotify", "external_id": "sp1", "position": int64(0)})
	add(staleFile, map[string]any{"source": "spotify", "external_id": "sp2", "position": int64(1)})
	add(userFile, nil)
	add(otherFile, map[string]any{"source": "tidal", "external_id": "td1", "position": int64(3)})

	if _, err := reconcilePlaylistTracks(f.db, playlistID.String(), "", []string{"sp1"}); err == nil {
		t.Error("reconcile without a source succeeded, want an error")
	}

	removed, err := reconcilePlaylistTracks(f.db, playlistID.String(), "spotify", []string{"sp1"})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if removed != 1 {
		t.Errorf("reconcile removed %d rows, want 1", removed)
	}
	rows := f.playlistRows(t, playlistID)
	if _, gone := rows[staleFile.String()]; gone {
		t.Error("the stale spotify row survived")
	}
	for name, id := range map[string]uuid.UUID{"seen spotify": seenFile, "user-added": userFile, "other-source": otherFile} {
		if _, ok := rows[id.String()]; !ok {
			t.Errorf("reconcile removed the %s row", name)
		}
	}

	if removed, err := reconcilePlaylistTracks(f.db, playlistID.String(), "spotify", []string{"sp1"}); err != nil || removed != 0 {
		t.Errorf("a repeated reconcile removed %d rows (err %v), want 0", removed, err)
	}

	if _, err := reconcilePlaylistTracks(f.db, playlistID.String(), "spotify", []string{}); err != nil {
		t.Fatalf("reconcile empty: %v", err)
	}
	rows = f.playlistRows(t, playlistID)
	if _, present := rows[seenFile.String()]; present {
		t.Error("the empty-seen reconcile left the spotify row behind")
	}
	if len(rows) != 2 {
		t.Errorf("after the empty reconcile %d rows remain, want the user and tidal rows only", len(rows))
	}
}

func TestSearchTracksFallsBackToTheAlbumArtist(t *testing.T) {
	f := newPlaylistFixture(t)
	mediaID, fileID := uuid.New(), uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type, album_artist) VALUES ($1, $2, 'Outlandos', 'music', 'The Police')`, mediaID, f.grantedLib)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title) VALUES ($1, $2, $3, 'Roxanne')`, fileID, mediaID, "music/"+fileID.String()+".flac")
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })

	results, err := searchMusicTracks(f.db, "Roxanne", "police", f.ownerName)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 || results[0]["artist"] != "The Police" {
		t.Fatalf("a file without an artist must carry its album artist, got %v", results)
	}
}

func TestAddTrackRemovesTheGhostOfTheSameExternalTrack(t *testing.T) {
	f := newPlaylistFixture(t)
	playlistID := f.seedPlaylist(t)
	fileID := f.seedTrack(t, f.grantedLib, "Album", "Track", "Artist")
	var ghostID string
	if err := f.db.QueryRow(`
		INSERT INTO playlist_ghost_tracks (playlist_id, title, source, external_id, position, duration_seconds, isrc)
		VALUES ($1, 'Track', 'spotify', 'sp-1', 3, 200, 'ISRC1') RETURNING id`, playlistID).Scan(&ghostID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(`
		INSERT INTO playlist_ghost_tracks (playlist_id, title, source, external_id, position)
		VALUES ($1, 'Other', 'spotify', 'sp-2', 4) RETURNING id`, playlistID).Scan(new(string)); err != nil {
		t.Fatal(err)
	}

	if err := addPlaylistTrack(f.db, playlistID.String(), fileID.String(), map[string]any{"source": "spotify", "external_id": "sp-1", "position": 3.0}); err != nil {
		t.Fatalf("addTrack: %v", err)
	}
	var ghosts int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM playlist_ghost_tracks WHERE playlist_id = $1`, playlistID).Scan(&ghosts); err != nil {
		t.Fatal(err)
	}
	if ghosts != 1 {
		t.Errorf("%d ghosts remain, want only the other external track", ghosts)
	}
	if rows := f.playlistRows(t, playlistID); rows[fileID.String()] != "3 spotify sp-1" {
		t.Errorf("track row = %q, want the ghost's place", rows[fileID.String()])
	}
}

// Backdates updated_at and hands back the stored value, so a later read can tell whether anything moved it
func (f *playlistFixture) agePlaylist(t *testing.T, playlistID uuid.UUID) time.Time {
	t.Helper()
	f.exec(`UPDATE playlists SET updated_at = $2 WHERE id = $1`, playlistID, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC))
	return f.playlistStamp(t, playlistID)
}

func (f *playlistFixture) playlistStamp(t *testing.T, playlistID uuid.UUID) time.Time {
	t.Helper()
	var stamp time.Time
	if err := f.db.QueryRow(`SELECT updated_at FROM playlists WHERE id = $1`, playlistID).Scan(&stamp); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	return stamp
}

func TestTrackWritesMoveUpdatedAtOnlyWhenTheyChangeARow(t *testing.T) {
	f := newPlaylistFixture(t)
	fileA := f.seedTrack(t, f.grantedLib, "Album A", "Track A", "Artist A")
	fileB := f.seedTrack(t, f.grantedLib, "Album B", "Track B", "Artist B")
	synced := func(externalID string, position int64) map[string]any {
		return map[string]any{"source": "spotify", "external_id": externalID, "position": position}
	}
	add := func(file uuid.UUID, opts map[string]any) func(uuid.UUID) error {
		return func(playlistID uuid.UUID) error {
			return addPlaylistTrack(f.db, playlistID.String(), file.String(), opts)
		}
	}
	remove := func(file uuid.UUID) func(uuid.UUID) error {
		return func(playlistID uuid.UUID) error {
			return removePlaylistTrack(f.db, playlistID.String(), file.String())
		}
	}
	reconcile := func(seen ...string) func(uuid.UUID) error {
		return func(playlistID uuid.UUID) error {
			_, err := reconcilePlaylistTracks(f.db, playlistID.String(), "spotify", seen)
			return err
		}
	}
	ghost := func(source, externalID string, position int64) func(uuid.UUID) error {
		return func(playlistID uuid.UUID) error {
			_, err := addPlaylistGhostTrack(f.db, playlistID.String(), map[string]any{
				"title": "Ghost", "artist": "Artist", "album": "Album", "source": source, "external_id": externalID,
				"position": position, "duration_ms": float64(200000), "isrc": "usabc1234567",
			})
			return err
		}
	}
	removeGhost := func(playlistID uuid.UUID) error {
		var ghostID string
		if err := f.db.QueryRow(`SELECT id FROM playlist_ghost_tracks WHERE playlist_id = $1`, playlistID).Scan(&ghostID); err != nil {
			return err
		}
		return removePlaylistGhostTrack(f.db, ghostID)
	}
	removeUnknownGhost := func(uuid.UUID) error {
		return removePlaylistGhostTrack(f.db, uuid.NewString())
	}
	clearGhosts := func(source string) func(uuid.UUID) error {
		return func(playlistID uuid.UUID) error {
			return clearPlaylistGhostTracks(f.db, playlistID.String(), source)
		}
	}
	cases := []struct {
		name  string
		seed  []func(uuid.UUID) error
		write func(uuid.UUID) error
		moves bool
	}{
		{"adding a new track moves it", nil, add(fileA, nil), true},
		{"adding a track the playlist holds leaves it", []func(uuid.UUID) error{add(fileA, nil)}, add(fileA, nil), false},
		{"a sync that adds a track moves it", nil, add(fileA, synced("sp1", 0)), true},
		{"a re-sync of an unchanged track leaves it", []func(uuid.UUID) error{add(fileA, synced("sp1", 0))}, add(fileA, synced("sp1", 0)), false},
		{"a re-sync that moves a track moves it", []func(uuid.UUID) error{add(fileA, synced("sp1", 0))}, add(fileA, synced("sp1", 2)), true},
		{"a sync that replaces a stale match moves it", []func(uuid.UUID) error{add(fileA, synced("sp1", 0))}, add(fileB, synced("sp1", 0)), true},
		{"removing a held track moves it", []func(uuid.UUID) error{add(fileA, nil)}, remove(fileA), true},
		{"removing a track the playlist lacks leaves it", nil, remove(fileA), false},
		{"a reconcile that drops a stale row moves it", []func(uuid.UUID) error{add(fileA, synced("sp1", 0)), add(fileB, synced("sp2", 1))}, reconcile("sp1"), true},
		{"a reconcile with nothing stale leaves it", []func(uuid.UUID) error{add(fileA, synced("sp1", 0))}, reconcile("sp1"), false},
		{"adding a ghost moves it", nil, ghost("spotify", "sp1", 0), true},
		{"adding a ghost without a sync identity moves it", []func(uuid.UUID) error{ghost("", "", 0)}, ghost("", "", 0), true},
		{"a re-sync of an unchanged ghost leaves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, ghost("spotify", "sp1", 0), false},
		{"a re-sync that moves a ghost moves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, ghost("spotify", "sp1", 2), true},
		{"removing a ghost moves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, removeGhost, true},
		{"removing a ghost that is gone leaves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, removeUnknownGhost, false},
		{"clearing the ghosts of a source moves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, clearGhosts("spotify"), true},
		{"clearing a source without ghosts leaves it", []func(uuid.UUID) error{ghost("spotify", "sp1", 0)}, clearGhosts("tidal"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playlistID := f.seedPlaylist(t)
			for _, seed := range tc.seed {
				if err := seed(playlistID); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}
			before := f.agePlaylist(t, playlistID)
			if err := tc.write(playlistID); err != nil {
				t.Fatalf("write: %v", err)
			}
			if moved := !f.playlistStamp(t, playlistID).Equal(before); moved != tc.moves {
				t.Errorf("updated_at moved = %v, want %v", moved, tc.moves)
			}
		})
	}
}

func TestATrackWriteAndItsStampCommitTogether(t *testing.T) {
	f := newPlaylistFixture(t)
	held := f.seedTrack(t, f.grantedLib, "Album A", "Track A", "Artist A")
	added := f.seedTrack(t, f.grantedLib, "Album B", "Track B", "Artist B")
	playlistID := f.seedPlaylist(t)
	if err := addPlaylistTrack(f.db, playlistID.String(), held.String(), map[string]any{"source": "spotify", "external_id": "sp1", "position": int64(0)}); err != nil {
		t.Fatal(err)
	}
	heldGhost, err := addPlaylistGhostTrack(f.db, playlistID.String(), map[string]any{"title": "Ghost", "source": "spotify", "external_id": "sp2", "position": int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	want, wantGhosts := f.playlistRows(t, playlistID), f.ghostRows(t, playlistID)
	defer dbtest.FailWrites(t, f.db, "playlists", "UPDATE")()

	writes := map[string]func() error{
		"addTrack":        func() error { return addPlaylistTrack(f.db, playlistID.String(), added.String(), nil) },
		"removeTrack":     func() error { return removePlaylistTrack(f.db, playlistID.String(), held.String()) },
		"reconcileTracks": func() error { _, err := reconcilePlaylistTracks(f.db, playlistID.String(), "spotify", nil); return err },
		"addGhostTrack": func() error {
			_, err := addPlaylistGhostTrack(f.db, playlistID.String(), map[string]any{"title": "New ghost", "source": "spotify", "external_id": "sp3"})
			return err
		},
		"removeGhostTrack": func() error { return removePlaylistGhostTrack(f.db, heldGhost) },
		"clearGhostTracks": func() error { return clearPlaylistGhostTracks(f.db, playlistID.String(), "spotify") },
	}
	for name, write := range writes {
		if err := write(); err == nil {
			t.Errorf("%s succeeded although its stamp could not be written", name)
		}
		if got := f.playlistRows(t, playlistID); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s left the rows at %v without its stamp, want %v", name, got, want)
		}
		if got := f.ghostRows(t, playlistID); fmt.Sprint(got) != fmt.Sprint(wantGhosts) {
			t.Errorf("%s left the ghosts at %v without its stamp, want %v", name, got, wantGhosts)
		}
	}
}

// Ghosts read as "position title source external_id" keyed by ghost id
func (f *playlistFixture) ghostRows(t *testing.T, playlistID uuid.UUID) map[string]string {
	t.Helper()
	rows, err := f.db.Query(`SELECT id, position, title, source, external_id FROM playlist_ghost_tracks WHERE playlist_id = $1`, playlistID)
	if err != nil {
		t.Fatalf("read ghosts: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, title, source, externalID string
		var position int
		if err := rows.Scan(&id, &position, &title, &source, &externalID); err != nil {
			t.Fatalf("scan ghost row: %v", err)
		}
		out[id] = fmt.Sprintf("%d %s %s %s", position, title, source, externalID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read ghosts: %v", err)
	}
	return out
}

func TestAPluginReadsTheISRCAndLengthOfMissingTracks(t *testing.T) {
	f := newPlaylistFixture(t)
	playlistID := f.seedPlaylist(t)
	dir := t.TempDir()
	script := fmt.Sprintf(`
		matinee.playlists.addGhostTrack(%[1]q, { title: 'Missing', artist: 'Band', album: 'Record', source: 's', external_id: '1', duration_ms: 181000, isrc: 'chabc2700001' })
		matinee.playlists.addGhostTrack(%[1]q, { title: 'Bare', source: 's', external_id: '2', position: 1 })
		var read = matinee.playlists.get(%[1]q).ghost_tracks.map(function (g) { return [g.title, g.isrc, g.duration_ms].join('|') }).join(' ')
	`, playlistID)
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	inst, err := newInstance(NewManager(Deps{DB: f.db, Dir: t.TempDir()}), dir, Manifest{ID: "reader", Name: "Reader", Version: "1.0.0", Main: "main.js", Scopes: []string{"playlists"}}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(inst.close)
	if got, want := inst.vm.Get("read").String(), "Missing|CHABC2700001|181000 Bare||0"; got != want {
		t.Errorf("the plugin read %q, want %q", got, want)
	}
}

func TestAGhostResyncKeepsItsID(t *testing.T) {
	f := newPlaylistFixture(t)
	playlistID := f.seedPlaylist(t)
	sync := func(position int64) string {
		t.Helper()
		id, err := addPlaylistGhostTrack(f.db, playlistID.String(), map[string]any{
			"title": "Ghost", "source": "spotify", "external_id": "sp1", "position": position,
		})
		if err != nil {
			t.Fatalf("addGhostTrack: %v", err)
		}
		return id
	}
	first := sync(0)
	if first == "" {
		t.Fatal("the first sync returned no id")
	}
	for _, resync := range []struct {
		name     string
		position int64
	}{{"an unchanged re-sync", 0}, {"a re-sync that moves it", 3}} {
		if id := sync(resync.position); id != first {
			t.Errorf("%s returned %q, want the stored id %q", resync.name, id, first)
		}
	}
	if ghosts := f.ghostRows(t, playlistID); len(ghosts) != 1 || ghosts[first] != "3 Ghost spotify sp1" {
		t.Errorf("ghosts = %v, want the one ghost at position 3", ghosts)
	}
}

func TestViewerScope(t *testing.T) {
	f := newPlaylistFixture(t)
	if viewer, err := viewerScope(f.db, f.ownerName); err != nil || viewer != f.owner.String() {
		t.Errorf("owner scope = (%q, %v), want the owner's id", viewer, err)
	}
	for name, username := range map[string]string{"an admin": f.adminName, "nobody named": ""} {
		if viewer, err := viewerScope(f.db, username); err != nil || viewer != "" {
			t.Errorf("%s scope = (%q, %v), want every library", name, viewer, err)
		}
	}
	if _, err := viewerScope(f.db, "plt-unknown"); err == nil {
		t.Error("an unknown username must be an error")
	}
}

// Ghost tracks hold their place in the same order as the tracks, so an appended track lands after them
func TestAnAppendedTrackLandsAfterTheGhosts(t *testing.T) {
	f := newPlaylistFixture(t)
	playlist := f.seedPlaylist(t)
	first := f.seedTrack(t, f.grantedLib, "Album", "One", "Artist")
	later := f.seedTrack(t, f.grantedLib, "Album", "Two", "Artist")
	if err := addPlaylistTrack(f.db, playlist.String(), first.String(), nil); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO playlist_ghost_tracks (playlist_id, title, position) VALUES ($1, 'Missing song', 4)`, playlist)
	if err := addPlaylistTrack(f.db, playlist.String(), later.String(), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.playlistRows(t, playlist)[later.String()]; got != "5 - -" {
		t.Errorf("appended track = %q, want position 5 after the ghost at 4", got)
	}
}
