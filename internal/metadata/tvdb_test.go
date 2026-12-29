// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Expired tokens must cause one re-login and a retry, and the v4 records must map to the stored ids and artwork

package metadata

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 401 for every authenticated request without the token the login handed out, which is what expiry looks like to the client
func tvdbExpiredTokenServer(t *testing.T, logins, requests *int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			*logins++
			_, _ = w.Write([]byte(`{"data":{"token":"fresh"}}`))
			return
		}
		*requests++
		if body == "" || r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTVDBReauthenticatesOnceOn401(t *testing.T) {
	logins, requests := 0, 0
	srv := tvdbExpiredTokenServer(t, &logins, &requests, `{"data":{"id":7,"name":"Gap Show"}}`)
	p := &TVDBProvider{APIKey: "test", Token: "stale", client: srv.Client(), baseURL: srv.URL}

	details, err := p.GetTVDetails("7")
	if err != nil {
		t.Fatalf("an expired token must not fail the fetch: %v", err)
	}
	if details.Title != "Gap Show" {
		t.Errorf("name = %q, want Gap Show", details.Title)
	}
	if logins != 1 {
		t.Errorf("logins = %d, want exactly one re-login", logins)
	}
	if requests != 2 {
		t.Errorf("series requests = %d, want the rejected one plus the retry", requests)
	}
	if p.Token != "fresh" {
		t.Errorf("token = %q, want the re-issued one", p.Token)
	}
}

func TestTVDBStopsAfterOneReauth(t *testing.T) {
	logins, requests := 0, 0
	srv := tvdbExpiredTokenServer(t, &logins, &requests, "")
	p := &TVDBProvider{APIKey: "test", Token: "stale", client: srv.Client(), baseURL: srv.URL}

	if _, err := p.SearchTV("Gap Show", nil); err == nil {
		t.Fatal("a persistent 401 must surface as an error")
	}
	if requests != 2 {
		t.Errorf("search requests = %d, want no more than one retry", requests)
	}
	if logins != 1 {
		t.Errorf("logins = %d, want exactly one re-login", logins)
	}
}

func TestTVDBSharesOneTokenPerKey(t *testing.T) {
	logins, requests := 0, 0
	srv := tvdbExpiredTokenServer(t, &logins, &requests, `{"data":{"id":7,"name":"Gap Show"}}`)
	first := &TVDBProvider{APIKey: "shared", client: srv.Client(), baseURL: srv.URL}
	second := &TVDBProvider{APIKey: "shared", client: srv.Client(), baseURL: srv.URL}

	for _, p := range []*TVDBProvider{first, second} {
		if _, err := p.GetTVDetails("7"); err != nil {
			t.Fatalf("fetch failed: %v", err)
		}
	}
	if logins != 1 {
		t.Errorf("logins = %d, want one login shared by both providers", logins)
	}
	if requests != 2 {
		t.Errorf("series requests = %d, want one per provider", requests)
	}
}

func TestTVDBReadsTheV4SeriesRecord(t *testing.T) {
	record := `{"data":{
		"id":81189,"name":"Breaking Bad","overview":"A teacher turns cook.","firstAired":"2008-01-20",
		"image":"https://artworks.thetvdb.com/banners/posters/81189-10.jpg",
		"genres":[{"name":"Drama"}],
		"remoteIds":[{"id":"1396","type":12,"sourceName":"TheMovieDB.com"},{"id":"tt0903747","type":2,"sourceName":"IMDB"}],
		"artworks":[
			{"image":"https://artworks.thetvdb.com/banners/graphical/81189-g21.jpg","type":1,"score":900},
			{"image":"https://artworks.thetvdb.com/banners/fanart/original/81189-2.jpg","type":3,"score":10},
			{"image":"https://artworks.thetvdb.com/banners/fanart/original/81189-9.jpg","type":3,"score":50}
		]}}`
	logins, requests := 0, 0
	srv := tvdbExpiredTokenServer(t, &logins, &requests, record)
	p := &TVDBProvider{APIKey: "test", Token: "fresh", client: srv.Client(), baseURL: srv.URL}

	details, err := p.GetTVDetails("81189")
	if err != nil {
		t.Fatal(err)
	}
	if details.ID != "81189" {
		t.Errorf("id = %q, want the numeric record id as the TVDB id", details.ID)
	}
	if details.ReleaseDate == nil || details.ReleaseDate.Format("2006-01-02") != "2008-01-20" {
		t.Errorf("first aired = %v, want 2008-01-20", details.ReleaseDate)
	}
	if details.IMDBID == nil || *details.IMDBID != "tt0903747" {
		t.Errorf("imdb id = %v, want the IMDB remote id", details.IMDBID)
	}
	if details.BackdropURL == nil || *details.BackdropURL != "https://artworks.thetvdb.com/banners/fanart/original/81189-9.jpg" {
		t.Errorf("backdrop = %v, want the best-scored background and never the banner strip", details.BackdropURL)
	}
	if details.PosterURL == nil || *details.PosterURL != "https://artworks.thetvdb.com/banners/posters/81189-10.jpg" {
		t.Errorf("poster = %v", details.PosterURL)
	}
	if ids := details.IDs("tvdb"); ids.TVDB != "81189" || ids.IMDB != "tt0903747" {
		t.Errorf("stored ids = %+v, want the TVDB and IMDb ids", ids)
	}
}

func TestTVDBSearchShowsTheResultImage(t *testing.T) {
	logins, requests := 0, 0
	srv := tvdbExpiredTokenServer(t, &logins, &requests, `{"data":[{"tvdb_id":"81189","name":"Breaking Bad","first_air_time":"2008-01-20","image_url":"https://artworks.thetvdb.com/banners/posters/81189-10.jpg"}]}`)
	p := &TVDBProvider{APIKey: "test", Token: "fresh", client: srv.Client(), baseURL: srv.URL}

	results, err := p.SearchTV("Breaking Bad", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ID != "81189" || results[0].PosterURL == nil || *results[0].PosterURL == "" {
		t.Fatalf("results = %+v, want the id and the image_url preview", results)
	}
}
