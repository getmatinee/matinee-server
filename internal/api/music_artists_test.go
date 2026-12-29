// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that one artist spelled two ways stays one artist in the listing

package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestArtistListingFoldsSpellingsThatDifferOnlyInCase(t *testing.T) {
	cases := []struct {
		name      string
		spellings []string
		filter    string
	}{
		{"ASCII spellings fold into one artist", []string{"Jay-Z", "JAY-Z"}, "jay-z"},
		{"non-ASCII spellings fold into one artist on SQLite too", []string{"Björk", "BJÖRK"}, "björk"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			library := f.seedLibrary(t, true)
			for _, spelling := range tc.spellings {
				media := uuid.New()
				f.exec(`INSERT INTO media (id, library_id, title, media_type, album_artist, created_at)
					VALUES ($1, $2, $3, 'music', $4, NOW())`, media, library, "Album by "+spelling, spelling)
				// An artist counts only where a track backs the album
				f.exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, $3)`,
					uuid.New(), media, "music/"+spelling+"/01.flac")
				t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, media) })
			}

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/api/music/artists", nil)
			c.Set("user_id", f.viewer.String())
			artists, err := f.server.musicArtistPage(c, &library, "", 10, 0)
			if err != nil {
				t.Fatalf("list artists: %v", err)
			}
			if len(artists) != 1 {
				names := make([]string, 0, len(artists))
				for _, a := range artists {
					names = append(names, a.Name)
				}
				t.Fatalf("got %d artists %v, want the two spellings folded into one", len(artists), names)
			}
			if artists[0].AlbumCount != 2 {
				t.Errorf("the folded artist holds %d albums, want 2", artists[0].AlbumCount)
			}

			total, err := f.server.musicArtistCount(c, &library, "")
			if err != nil {
				t.Fatalf("count artists: %v", err)
			}
			if total != 1 {
				t.Errorf("the count says %d artists, want 1", total)
			}

			titles := f.listedTitles(t, "/api/media?media_type=music&library_id="+library.String()+"&album_artist="+url.QueryEscape(tc.filter))
			if len(titles) != 2 {
				t.Errorf("the album_artist filter %q found %v, want both albums", tc.filter, titles)
			}
		})
	}
}
