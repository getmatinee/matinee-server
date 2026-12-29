// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the shared page window, its limit clamp, pages that continue where the last ended and the announced total

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestPageQueryClampsLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name      string
		query     string
		def       int
		wantPage  int
		wantLimit int
	}{
		{"missing falls back to the default", "", 100, 1, 100},
		{"above the cap is clamped", "limit=1000", 100, 1, 500},
		{"at the cap stays", "limit=500", 100, 1, 500},
		{"zero and a negative page fall back", "limit=0&page=-3", 100, 1, 100},
		{"garbage falls back", "limit=abc&page=x", 25, 1, 25},
		{"page carries through", "page=3&limit=40", 100, 3, 40},
	}
	for _, tc := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/x?"+tc.query, nil)
		got := pageQuery(c, tc.def)
		if got.page != tc.wantPage || got.limit != tc.wantLimit {
			t.Errorf("%s: pageQuery = page %d limit %d, want page %d limit %d", tc.name, got.page, got.limit, tc.wantPage, tc.wantLimit)
		}
	}
	if got := (pageWindow{page: 3, limit: 40}).offset(); got != 80 {
		t.Errorf("offset of page 3 at 40 = %d, want 80", got)
	}
}

func (f *authzFixture) trackPage(t *testing.T, query string) ([]string, string) {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/music/tracks?"+query, "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/music/tracks?%s: %d %s", query, recorder.Code, recorder.Body.String())
	}
	var tracks []struct {
		ID string `json:"media_file_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &tracks); err != nil {
		t.Fatalf("decode tracks: %v", err)
	}
	ids := make([]string, 0, len(tracks))
	for _, track := range tracks {
		ids = append(ids, track.ID)
	}
	return ids, recorder.Header().Get("X-Total-Count")
}

func TestMusicTracksArePaged(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	albumID := f.seedAlbum(t, libraryID, "")
	var ids []string
	for n := 1; n <= 5; n++ {
		ids = append(ids, f.seedAlbumTrack(t, albumID, n).String())
	}
	scope := "library_id=" + libraryID.String()

	second, total := f.trackPage(t, scope+"&limit=2&page=2")
	if total != "5" {
		t.Fatalf("total on page 2 = %q, want 5", total)
	}
	if len(second) != 2 || second[0] != ids[2] || second[1] != ids[3] {
		t.Fatalf("page 2 at limit 2 = %v, want tracks 3 and 4 %v", second, ids[2:4])
	}
	last, _ := f.trackPage(t, scope+"&limit=2&page=3")
	if len(last) != 1 || last[0] != ids[4] {
		t.Fatalf("page 3 at limit 2 = %v, want only track 5", last)
	}
	if beyond, _ := f.trackPage(t, scope+"&limit=2&page=4"); len(beyond) != 0 {
		t.Fatalf("page past the end = %v, want none", beyond)
	}
}

func TestMusicTracksListingIsCappedAt500(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	albumID := f.seedAlbum(t, libraryID, "")
	for n := 1; n <= maxListLimit+1; n++ {
		f.seedAlbumTrack(t, albumID, n)
	}
	scope := "library_id=" + libraryID.String()

	page, total := f.trackPage(t, scope+"&limit=100000")
	if len(page) != maxListLimit {
		t.Fatalf("limit=100000 returned %d tracks, want the cap of %d", len(page), maxListLimit)
	}
	if total != fmt.Sprint(maxListLimit+1) {
		t.Fatalf("total = %q, want %d", total, maxListLimit+1)
	}
	if rest, _ := f.trackPage(t, scope+"&page=2"); len(rest) != 1 {
		t.Fatalf("default page 2 returned %d tracks, want the one left over", len(rest))
	}
}

func TestPlaylistListingCarriesPageAndTotal(t *testing.T) {
	f := newAuthzFixture(t)
	first := f.seedPlaylist(t, f.admin)
	second := f.seedPlaylist(t, f.admin)

	recorder := f.do(t, http.MethodGet, "/api/playlists?limit=1&page=2", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/playlists: %d %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Playlists []struct {
			ID uuid.UUID `json:"id"`
		} `json:"playlists"`
		Total int `json:"total"`
		Page  int `json:"page"`
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode playlists: %v", err)
	}
	if body.Total != 2 || body.Page != 2 || body.Limit != 1 {
		t.Fatalf("envelope = total %d page %d limit %d, want 2 2 1", body.Total, body.Page, body.Limit)
	}
	if len(body.Playlists) != 1 || (body.Playlists[0].ID != first && body.Playlists[0].ID != second) {
		t.Fatalf("page 2 at limit 1 = %+v, want exactly one of the two seeded playlists", body.Playlists)
	}
}

func TestMetadataReviewPagesStayWithinTheirCap(t *testing.T) {
	f := newAuthzFixture(t)
	cases := []struct {
		name  string
		query string
		want  float64
	}{
		{"missing takes the default", "", 50},
		{"inside the cap stays", "limit=120", 120},
		{"above the cap is clamped", "limit=1000", 200},
	}
	for _, tc := range cases {
		recorder := f.do(t, http.MethodGet, "/api/admin/metadata/review?"+tc.query, "", f.adminToken, false)
		var page map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("%s: answered %d: %s", tc.name, recorder.Code, recorder.Body.String())
		}
		if page["limit"] != tc.want {
			t.Errorf("%s: limit = %v, want %v", tc.name, page["limit"], tc.want)
		}
	}
}

func TestReviewSourceConflictsAndPreview(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MediaPath = t.TempDir()
	library := f.seedLibrary(t, true)
	for i, name := range []string{"Dune (2021).mkv", "Dune (1984).mkv", "Dune (1984) [tmdb-99].mkv", "Unrelated (2021).mkv"} {
		id := f.seedMedia(t, library, "movie")
		file := f.seedFile(t, id, 1)
		f.exec(`UPDATE media SET title = 'Dune', release_date = '1984-01-01', metadata_status = 'matched', tmdb_id = 1, metadata_locked = $2 WHERE id = $1`, id, i == 3)
		f.exec(`UPDATE media_files SET file_path = $2 WHERE id = $1`, file, library.String()+"/"+name)
	}
	for _, tc := range []struct {
		query string
		total int
	}{
		{"view=conflicts&type=movie", 2},
		{"view=sources&library_id=" + library.String(), 3},
		{"view=conflicts&type=music", 0},
	} {
		rec := f.do(t, http.MethodGet, "/api/admin/metadata/review?limit=1&"+tc.query, "", f.adminToken, false)
		var page struct {
			Items []metadataReviewItem
			Total int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || page.Total != tc.total || len(page.Items) != min(tc.total, 1) {
			t.Fatalf("%s returned %d %s", tc.query, rec.Code, rec.Body)
		}
		if len(page.Items) > 0 && (page.Items[0].SourceTitle != "Dune" || page.Items[0].SourceYear == nil || page.Items[0].MetadataStatus != "matched") {
			t.Fatalf("unexpected source preview %s", rec.Body)
		}
	}
	album := f.seedMedia(t, library, "music")
	track := f.seedFile(t, album, 1)
	f.exec(`UPDATE media_files SET file_path = $2 WHERE id = $1`, track, library.String()+"/Record (1991)/Disc 1/01.mp3")
	albumPreview := f.do(t, http.MethodGet, "/api/admin/metadata/review?view=sources&type=music&library_id="+library.String(), "", f.adminToken, false)
	var preview struct{ Items []metadataReviewItem }
	if err := json.Unmarshal(albumPreview.Body.Bytes(), &preview); err != nil || len(preview.Items) != 1 || preview.Items[0].SourceTitle != "Record" || preview.Items[0].SourceYear == nil || *preview.Items[0].SourceYear != 1991 {
		t.Fatalf("album source preview %s", albumPreview.Body)
	}
	f.exec(`UPDATE media SET metadata_status = 'unmatched', metadata_locked = TRUE, album_artist = 'Band' WHERE id = $1`, album)
	unmatched := f.do(t, http.MethodGet, "/api/admin/metadata/review?status=unmatched&type=music", "", f.adminToken, false)
	var open struct{ Items []metadataReviewItem }
	if err := json.Unmarshal(unmatched.Body.Bytes(), &open); err != nil || len(open.Items) != 1 || !open.Items[0].MetadataLocked || open.Items[0].Artist != "Band" {
		t.Fatalf("lock and artist of an unmatched album %s", unmatched.Body)
	}
	rec := f.do(t, http.MethodGet, "/api/admin/metadata/review?view=sources", "", f.adminToken, false)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unscoped preview returned %d", rec.Code)
	}
}
