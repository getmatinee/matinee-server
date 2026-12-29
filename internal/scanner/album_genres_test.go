// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for album genres built from the stored genre tags of every track

package scanner

import (
	"context"
	"strings"
	"testing"
)

// Scans read only the tracks that changed, so the album genres must come from the stored tags of the others
func TestRetaggingOneTrackKeepsTheGenresOfTheOthers(t *testing.T) {
	r, library := newTestScanner(t, "music")
	album := insertMedia(t, r, library, "Mixed", "music", "music/Mixed/01.flac", "music/Mixed/02.flac")
	for path, genres := range map[string]string{"music/Mixed/01.flac": `["Rock"]`, "music/Mixed/02.flac": `["Hip-hop"]`} {
		if _, err := r.deps.DB.Exec(`UPDATE media_files SET genres = $1 WHERE file_path = $2`, genres, path); err != nil {
			t.Fatal(err)
		}
	}
	tracks := []musicTrackFile{{path: "/media/music/Mixed/01.flac"}, {path: "/media/music/Mixed/02.flac"}}
	retagged := []audioFileTags{{path: "/media/music/Mixed/02.flac", genres: []string{"Hip-hop"}}}

	r.applyAlbumTags(context.Background(), library, album, tracks, retagged, map[string]knownMediaFile{})

	rows, err := r.deps.DB.Query(`SELECT g.name FROM media_genres mg JOIN genres g ON g.id = mg.genre_id WHERE mg.media_id = $1 ORDER BY g.name`, album)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, "|"); got != "Hip-hop|Rock" {
		t.Errorf("album genres = %s, want the genres of both tracks", got)
	}
}
