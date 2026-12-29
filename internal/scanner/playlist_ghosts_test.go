// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for what a music scan leaves behind when a file goes, and the guards that keep tags and folder covers off an identified album

package scanner

import (
	"context"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

func seedPlaylist(t *testing.T, r *Scanner) uuid.UUID {
	t.Helper()
	owner, playlist := uuid.New(), uuid.New()
	if _, err := r.deps.DB.Exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		owner, "gh-"+owner.String(), "gh-"+owner.String()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO playlists (id, owner_id, name) VALUES ($1, $2, 'ghosts')`, playlist, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = r.deps.DB.Exec(`DELETE FROM playlists WHERE id = $1`, playlist)
		_, _ = r.deps.DB.Exec(`DELETE FROM users WHERE id = $1`, owner)
	})
	return playlist
}

func TestARemovedTrackLeavesItsPlaylistEntriesAsGhosts(t *testing.T) {
	r, library := newTestScanner(t, "music")
	album := insertMedia(t, r, library, "Outlandos", "music", "music/Outlandos/01.flac")
	if _, err := r.deps.DB.Exec(`UPDATE media SET album_artist = 'The Police' WHERE id = $1`, album); err != nil {
		t.Fatal(err)
	}
	var fileID uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE media_id = $1`, album).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET title = 'Roxanne', duration_seconds = 193, isrc = 'GBAAA7800001' WHERE id = $1`, fileID); err != nil {
		t.Fatal(err)
	}
	synced, manual := seedPlaylist(t, r), seedPlaylist(t, r)
	for _, row := range []struct {
		playlist uuid.UUID
		source   any
		external any
		position int
	}{{synced, "spotify", "sp-1", 7}, {manual, nil, nil, 2}} {
		if _, err := r.deps.DB.Exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id, position, source, external_id) VALUES ($1, $2, $3, $4, $5)`,
			row.playlist, fileID, row.position, row.source, row.external); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, _, err := r.removeMissingFiles(library, []missingMediaFile{{mediaFileID: fileID, mediaID: album, mediaType: "music", filePath: "music/Outlandos/01.flac"}}, 1); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		playlist                 uuid.UUID
		source, external         string
		position, duration       int
		artist, albumTitle, isrc string
	}{
		{synced, "spotify", "sp-1", 7, 193, "The Police", "Outlandos", "GBAAA7800001"},
		{manual, "", "", 2, 193, "The Police", "Outlandos", "GBAAA7800001"},
	} {
		var title, artist, albumTitle, source, external, isrc string
		var position, duration int
		if err := r.deps.DB.QueryRow(`SELECT title, artist, album, source, external_id, position, COALESCE(duration_seconds, 0), COALESCE(isrc, '')
			FROM playlist_ghost_tracks WHERE playlist_id = $1`, tc.playlist).Scan(&title, &artist, &albumTitle, &source, &external, &position, &duration, &isrc); err != nil {
			t.Fatalf("ghost of playlist %s: %v", tc.playlist, err)
		}
		if title != "Roxanne" || artist != tc.artist || albumTitle != tc.albumTitle || source != tc.source || external != tc.external ||
			position != tc.position || duration != tc.duration || isrc != tc.isrc {
			t.Errorf("ghost = %s/%s/%s %q %q %d %d %s, want the file's facts at the entry's place", title, artist, albumTitle, source, external, position, duration, isrc)
		}
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, album); n != 0 {
		t.Error("the album without files must still be removed")
	}
}

func TestARemovedFileMovesTheStampOfThePlaylistsThatHeldIt(t *testing.T) {
	for _, scenario := range []string{"removed", "rolled back"} {
		t.Run(scenario, func(t *testing.T) {
			r, library := newTestScanner(t, "music")
			album := insertMedia(t, r, library, "Album", "music", "music/Album/01.flac", "music/Album/02.flac")
			gone, kept := fileIDOfPath(t, r, "music/Album/01.flac"), fileIDOfPath(t, r, "music/Album/02.flac")
			holding, other := seedPlaylist(t, r), seedPlaylist(t, r)
			before := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
			for playlist, file := range map[uuid.UUID]uuid.UUID{holding: gone, other: kept} {
				if _, err := r.deps.DB.Exec(`UPDATE playlists SET updated_at = $2 WHERE id = $1`, playlist, before); err != nil {
					t.Fatal(err)
				}
				if _, err := r.deps.DB.Exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id, position) VALUES ($1, $2, 0)`, playlist, file); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "rolled back" {
				defer dbtest.FailWrites(t, r.deps.DB, "media_files", "DELETE")()
			}

			_, _, _, err := r.removeMissingFiles(library, []missingMediaFile{{mediaFileID: gone, mediaID: album, mediaType: "music", filePath: "music/Album/01.flac"}}, 1)
			if failed := err != nil; failed != (scenario == "rolled back") {
				t.Fatalf("removeMissingFiles error = %v", err)
			}

			for playlist, moves := range map[uuid.UUID]bool{holding: scenario == "removed", other: false} {
				var at time.Time
				if err := r.deps.DB.QueryRow(`SELECT updated_at FROM playlists WHERE id = $1`, playlist).Scan(&at); err != nil {
					t.Fatalf("read updated_at: %v", err)
				}
				if moved := !at.Equal(before); moved != moves {
					t.Errorf("playlist %s updated_at moved = %v, want %v", playlist, moved, moves)
				}
			}
		})
	}
}

func TestRetaggingDoesNotRenameAnIdentifiedAlbum(t *testing.T) {
	r, library := newTestScanner(t, "music")
	identified := insertMedia(t, r, library, "Catalog Title", "music", "music/A/01.flac")
	if _, err := r.deps.DB.Exec(`UPDATE media SET album_artist = 'Catalog Artist', audiodb_id = '42' WHERE id = $1`, identified); err != nil {
		t.Fatal(err)
	}
	fresh := insertMedia(t, r, library, "Folder Name", "music", "music/B/01.flac")
	tags := func(dir string) []audioFileTags {
		return []audioFileTags{{path: "/media/music/" + dir + "/01.flac", album: "Tagged Title", albumArtist: "Tagged Artist", year: 1999, releaseGroupID: "rg-1"}}
	}
	r.applyAlbumTags(context.Background(), library, identified, []musicTrackFile{{path: "/media/music/A/01.flac"}}, tags("A"), nil)
	r.applyAlbumTags(context.Background(), library, fresh, []musicTrackFile{{path: "/media/music/B/01.flac"}}, tags("B"), nil)

	read := func(id uuid.UUID) (string, string, string, string) {
		var title, artist, year, mb string
		if err := r.deps.DB.QueryRow(`SELECT title, COALESCE(album_artist, ''), COALESCE(CAST(release_date AS TEXT), ''), COALESCE(musicbrainz_id, '') FROM media WHERE id = $1`, id).Scan(&title, &artist, &year, &mb); err != nil {
			t.Fatal(err)
		}
		return title, artist, year, mb
	}
	if title, artist, year, mb := read(identified); title != "Catalog Title" || artist != "Catalog Artist" || year == "" || mb != "" {
		t.Errorf("identified album = %q by %q year %q mb %q, want the catalog's name with the tag year and no seeded id", title, artist, year, mb)
	}
	if title, artist, _, mb := read(fresh); title != "Tagged Title" || artist != "Tagged Artist" || mb != "rg-1" {
		t.Errorf("unidentified album = %q by %q mb %q, want the tags applied and the release group seeded", title, artist, mb)
	}
}

func TestTaggedReleaseGroupNeedsAgreement(t *testing.T) {
	if got := taggedReleaseGroup([]audioFileTags{{releaseGroupID: "a"}, {}, {releaseGroupID: "a"}}); got != "a" {
		t.Errorf("agreeing tags = %q, want a", got)
	}
	if got := taggedReleaseGroup([]audioFileTags{{releaseGroupID: "a"}, {releaseGroupID: "b"}}); got != "" {
		t.Errorf("disagreeing tags = %q, want none", got)
	}
}

func TestTheFolderCoverLeavesAChosenCoverAlone(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	album := insertMedia(t, r, library, "Covered", "music", "music/Covered/01.flac")
	touch(t, root, "music/Covered/chosen.jpg")
	set := func(url string) {
		if _, err := r.deps.DB.Exec(`UPDATE media SET poster_url = $2 WHERE id = $1`, album, url); err != nil {
			t.Fatal(err)
		}
	}
	poster := func() string {
		var url string
		if err := r.deps.DB.QueryRow(`SELECT COALESCE(poster_url, '') FROM media WHERE id = $1`, album).Scan(&url); err != nil {
			t.Fatal(err)
		}
		return url
	}
	folder := "/api/assets?path=music%2FCovered%2Ffolder.jpg"

	r.applyFolderCover(album, folder)
	if poster() != folder {
		t.Fatal("an album without a cover takes the folder cover")
	}
	set("/api/assets?path=music%2FCovered%2Fchosen.jpg")
	r.applyFolderCover(album, folder)
	if poster() != "/api/assets?path=music%2FCovered%2Fchosen.jpg" {
		t.Error("a cover that still exists must not be replaced by the folder cover")
	}
	set("/api/assets?path=music%2FCovered%2Fgone.jpg")
	r.applyFolderCover(album, folder)
	if poster() != folder {
		t.Error("a cover whose file is gone gives way to the folder cover")
	}
}

func TestAMusicAlbumWithoutAProviderIDGradesPartial(t *testing.T) {
	r, library := newTestScanner(t, "music")
	album := insertMedia(t, r, library, "Local Only", "music", "music/Local/01.flac")
	apply := metadata.ApplyContext{Context: context.Background(), DB: r.deps.DB}
	if err := apply.ApplyGenres(album, []string{"Rock"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media SET poster_url = '/c.jpg' WHERE id = $1`, album); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var s string
		if err := r.deps.DB.QueryRow(`SELECT metadata_status FROM media WHERE id = $1`, album).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	r.MarkMetadataAttempt(album, nil)
	if got := status(); got != "partial" {
		t.Errorf("a cover and tag genres alone grade %q, want partial so the refresh still asks a provider", got)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media SET musicbrainz_id = 'rg-1' WHERE id = $1`, album); err != nil {
		t.Fatal(err)
	}
	r.MarkMetadataAttempt(album, nil)
	if got := status(); got != "matched" {
		t.Errorf("with a provider id the album grades %q, want matched", got)
	}
}
