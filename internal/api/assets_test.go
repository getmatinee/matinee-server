// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The asset route hands out artwork only, of libraries the viewer may open, and only while the credential behind the token lives

package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

// Media root with a granted library "Movies", an ungranted "Private" and a folder no library claims
func newAssetFixture(t *testing.T) (*authzFixture, string, uuid.UUID) {
	t.Helper()
	f := newAuthzFixture(t)
	media := t.TempDir()
	f.server.config.MediaPath = media
	f.server.config.MetadataCachePath = t.TempDir()
	for _, name := range []string{
		"Movies/Film (2020)/poster.jpg", "Movies/Film (2020)/fanart.WEBP", "Movies/Film (2020)/Film (2020).mkv",
		"Movies/Film (2020)/Film (2020).de.srt", "Movies/Film (2020)/movie.nfo", "Private/Home (2021)/poster.jpg", "Loose/poster.jpg",
	} {
		full := filepath.Join(media, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	movies, private := f.seedLibrary(t, true), f.seedLibrary(t, false)
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'Movies'), ($2, 'Private')`, movies, private)
	return f, media, movies
}

func (f *authzFixture) assetStatus(t *testing.T, path, token string) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	f.server.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/assets?path="+url.QueryEscape(path)+"&token="+url.QueryEscape(token), nil))
	return recorder.Code
}

func TestAssetRouteServesArtworkOnly(t *testing.T) {
	f, media, _ := newAssetFixture(t)
	token := f.assetToken(t, f.viewerToken)
	cases := []struct {
		name string
		path string
		want int
	}{
		{"poster is served", "Movies/Film (2020)/poster.jpg", http.StatusOK},
		{"artwork extension is case-insensitive", "Movies/Film (2020)/fanart.WEBP", http.StatusOK},
		{"video file is refused", "Movies/Film (2020)/Film (2020).mkv", http.StatusForbidden},
		{"subtitle is refused", "Movies/Film (2020)/Film (2020).de.srt", http.StatusForbidden},
		{"nfo is refused", "Movies/Film (2020)/movie.nfo", http.StatusForbidden},
		{"absolute video path is refused", filepath.Join(media, "Movies/Film (2020)/Film (2020).mkv"), http.StatusForbidden},
	}
	for _, tc := range cases {
		if code := f.assetStatus(t, tc.path, token); code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, code, tc.want)
		}
	}
}

func TestAssetRouteFollowsGrantsKidsModeAndTheSession(t *testing.T) {
	f, _, movies := newAssetFixture(t)
	viewer := f.assetToken(t, f.viewerToken)
	admin := f.assetToken(t, f.adminToken)
	kidsViewer := f.assetToken(t, f.kidsViewerToken)
	cases := []struct {
		name  string
		path  string
		token string
		want  int
	}{
		{"granted library", "Movies/Film (2020)/poster.jpg", viewer, http.StatusOK},
		{"library without a grant", "Private/Home (2021)/poster.jpg", viewer, http.StatusNotFound},
		{"folder no library claims", "Loose/poster.jpg", viewer, http.StatusNotFound},
		{"admin sees an ungranted library", "Private/Home (2021)/poster.jpg", admin, http.StatusOK},
		{"admin sees the whole media root", "Loose/poster.jpg", admin, http.StatusOK},
		{"kids mode without a kids grant", "Movies/Film (2020)/poster.jpg", kidsViewer, http.StatusNotFound},
	}
	for _, tc := range cases {
		if code := f.assetStatus(t, tc.path, tc.token); code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, code, tc.want)
		}
	}

	f.exec(`INSERT INTO kids_library_permissions (user_id, library_id) VALUES ($1, $2)`, f.viewer, movies)
	f.server.assetViewers = nil
	if code := f.assetStatus(t, "Movies/Film (2020)/poster.jpg", kidsViewer); code != http.StatusOK {
		t.Errorf("kids mode with a kids grant answered %d", code)
	}

	if recorder := f.do(t, http.MethodPost, "/api/auth/logout", "", f.viewerToken, false); recorder.Code != http.StatusOK {
		t.Fatalf("logout answered %d: %s", recorder.Code, recorder.Body.String())
	}
	f.server.assetViewers = nil
	if code := f.assetStatus(t, "Movies/Film (2020)/poster.jpg", viewer); code != http.StatusUnauthorized {
		t.Errorf("the asset token outlived its session with %d", code)
	}
}

// Somebody who once saw a poster still knows its address, and the hashed name tells nothing about its library
func TestCachedArtworkFollowsTheAccessOfItsTitle(t *testing.T) {
	f, _, movies := newAssetFixture(t)
	cache := f.server.config.MetadataCachePath
	place := func(path string) string {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cached := func(name, kind string) (path, stored string) {
		path = place(metadata.GetImagePath(name, kind, "cache", cache))
		return path, *f.server.assetURLFromPath(filepath.Dir(path), path)
	}
	hidden := f.seedLibrary(t, false)
	film, foreign, adult := f.seedMedia(t, movies, "movie"), f.seedMedia(t, hidden, "movie"), f.seedMedia(t, movies, "movie")
	filmPoster, stored := cached("film.mkv", "poster")
	f.exec(`UPDATE media SET poster_url = $2, certification_age = 6 WHERE id = $1`, film, stored)
	foreignPoster, stored := cached("foreign.mkv", "poster")
	foreignBackdrop, storedBackdrop := cached("foreign.mkv", "backdrop")
	f.exec(`UPDATE media SET poster_url = $2, backdrop_url = $3, certification_age = 6 WHERE id = $1`, foreign, stored, storedBackdrop)
	adultPoster, stored := cached("adult.mkv", "poster")
	f.exec(`UPDATE media SET poster_url = $2, certification_age = 18 WHERE id = $1`, adult, stored)
	sharedPoster, stored := cached("shared.mkv", "poster")
	for _, library := range []uuid.UUID{movies, hidden} {
		f.exec(`UPDATE media SET poster_url = $2, certification_age = 6 WHERE id = $1`, f.seedMedia(t, library, "movie"), stored)
	}
	first, _ := f.seedEpisodes(t, hidden)
	seasonPoster, stored := cached("Show/Season 1", "poster")
	f.exec(`UPDATE tv_seasons SET poster_url = $2 WHERE id = (SELECT season_id FROM tv_episodes WHERE media_file_id = $1)`, first, stored)
	still, stored := cached("Show/e1.mkv", "still")
	f.exec(`UPDATE tv_episodes SET still_url = $2 WHERE media_file_id = $1`, first, stored)
	cover, stored := cached("album.flac", "poster")
	f.exec(`UPDATE media SET poster_url = $2 WHERE id = $1`, f.seedMedia(t, hidden, "music"), stored)
	f.exec(`INSERT INTO playlists (id, owner_id, name, cover_url) VALUES ($1, $2, 'Road trip', $3)`, uuid.New(), f.admin, stored)
	leftover, _ := cached("gone.mkv", "poster")
	portrait := place(filepath.Join(cache, "people", "31.jpg"))
	preview := place(filepath.Join(transcode.TrickplayDir(cache, first.String()), "00001.jpg"))
	f.exec(`INSERT INTO kids_library_permissions (user_id, library_id) VALUES ($1, $2)`, f.viewer, movies)

	viewer, kids, admin := f.assetToken(t, f.viewerToken), f.assetToken(t, f.kidsViewerToken), f.assetToken(t, f.adminToken)
	for _, tc := range []struct {
		name                string
		path                string
		viewer, kids, admin int
	}{
		{"poster of a granted title", filmPoster, 200, 200, 200},
		{"poster of another library", foreignPoster, 404, 404, 200},
		{"backdrop of another library", foreignBackdrop, 404, 404, 200},
		{"season poster of another library", seasonPoster, 404, 404, 200},
		{"episode still of another library", still, 404, 404, 200},
		{"poster of a title above the age of the profile", adultPoster, 200, 404, 200},
		{"poster two titles share, one of them granted", sharedPoster, 200, 200, 200},
		{"cover somebody picked for a playlist", cover, 200, 200, 200},
		{"artwork no title holds", leftover, 200, 200, 200},
		{"portrait", portrait, 200, 200, 200},
		{"seek preview, which has its own route", preview, 404, 404, 404},
	} {
		for _, call := range []struct {
			who, token string
			want       int
		}{{"viewer", viewer, tc.viewer}, {"kids profile", kids, tc.kids}, {"admin", admin, tc.admin}} {
			if code := f.assetStatus(t, tc.path, call.token); code != call.want {
				t.Errorf("%s answers the %s %d, want %d", tc.name, call.who, code, call.want)
			}
		}
	}

	// Half a minute later a new title is known, a replaced one is found again and a revoked grant counts
	later := func() {
		f.server.artworkAccess.loaded = time.Now().Add(-assetViewerTTL)
		f.server.artworkAccess.decided = time.Now().Add(-assetViewerTTL)
	}
	newPoster, stored := cached("new.mkv", "poster")
	f.exec(`UPDATE media SET poster_url = $2 WHERE id = $1`, f.seedMedia(t, hidden, "movie"), stored)
	f.exec(`UPDATE media SET poster_url = NULL WHERE id = $1`, film)
	f.exec(`UPDATE media SET poster_url = $2 WHERE id = $1`, f.seedMedia(t, movies, "movie"), *f.server.assetURLFromPath("", filmPoster))
	f.exec(`UPDATE media SET library_id = $2 WHERE id = $1`, film, hidden)
	later()
	if code := f.assetStatus(t, newPoster, viewer); code != http.StatusNotFound {
		t.Errorf("a poster stored after the last look at the titles answered %d", code)
	}
	later()
	if code := f.assetStatus(t, filmPoster, viewer); code != http.StatusOK {
		t.Errorf("the poster of a title that was replaced answered %d", code)
	}
	f.exec(`DELETE FROM library_permissions WHERE user_id = $1`, f.viewer)
	later()
	if code := f.assetStatus(t, filmPoster, viewer); code != http.StatusNotFound {
		t.Errorf("a poster outlived the revoked grant with %d", code)
	}
}

func TestAssetRouteChecksTheDeepestLibraryFolder(t *testing.T) {
	f, media, movies := newAssetFixture(t)
	f.exec(`DELETE FROM library_paths`)
	outer := f.seedLibrary(t, false)
	// The roots come back in library id order, so the outer library has to sort first to catch a first-match lookup
	for outer.String() > movies.String() {
		outer = f.seedLibrary(t, false)
	}
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, $2)`, outer, media)
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'Movies')`, movies)
	token := f.assetToken(t, f.viewerToken)
	if code := f.assetStatus(t, "Movies/Film (2020)/poster.jpg", token); code != http.StatusOK {
		t.Errorf("artwork of the granted inner library answered %d", code)
	}
	if code := f.assetStatus(t, "Loose/poster.jpg", token); code != http.StatusNotFound {
		t.Errorf("artwork only the ungranted outer library holds answered %d", code)
	}
}

// Pages keep picture addresses longer than the token in them lives
func TestAnExpiredPictureTokenFallsBackToTheSignIn(t *testing.T) {
	f, _, _ := newAssetFixture(t)
	status := func(query, header string) int {
		request := httptest.NewRequest(http.MethodGet, "/api/assets?path="+url.QueryEscape("Movies/Film (2020)/poster.jpg")+"&token="+url.QueryEscape(query), nil)
		if header != "" {
			request.Header.Set("Authorization", "Bearer "+header)
		}
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, request)
		return recorder.Code
	}
	valid := f.assetToken(t, f.viewerToken)
	if code := status("expired", valid); code != http.StatusOK {
		t.Errorf("an old address with a current sign-in answered %d", code)
	}
	if code := status(valid, "expired"); code != http.StatusOK {
		t.Errorf("a current address with an old header answered %d", code)
	}
	if code := status("expired", "expired"); code != http.StatusUnauthorized {
		t.Errorf("two unusable tokens answered %d", code)
	}
}
