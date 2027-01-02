// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the artist details endpoint

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
)

func TestTheArtistPageServesTheStoredRowAndSkipsCompilations(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`INSERT INTO artists (name_key, name, biography, lookup_language, country, formed_year, genre, website, fetched_at)
		VALUES ($1, 'Rammstein', 'Rammstein ist eine deutsche Band.', '', 'Germany', 1994, 'Industrial Metal', 'https://www.rammstein.de', NOW())`,
		metadata.ArtistKey("Rammstein"))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM artists`) })

	read := func(name string) musicArtistDetails {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/music/artist?name="+name, "", f.viewerToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("artist answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var body struct {
			Artist musicArtistDetails `json:"artist"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Artist
	}
	// The spelling of the albums may differ in case from the stored name
	artist := read("RAMMSTEIN")
	if artist.Name != "Rammstein" || artist.Biography == "" || artist.Country != "Germany" || artist.FormedYear != 1994 {
		t.Errorf("artist = %+v, want the stored row", artist)
	}

	compilation := read("Various%20Artists")
	if compilation.Biography != "" || compilation.Name != "Various Artists" {
		t.Errorf("a compilation credit answered %+v", compilation)
	}
	var rows int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM artists`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("artists rows = %d, want the one seeded and none for the compilation", rows)
	}
}

// Lookups spend the shared provider quota and write rows, so only an artist the caller can browse outside kids mode is fetched
func TestArtistLookupsRunOnlyForAVisibleArtist(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM artists`) })
	var calls atomic.Int32
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"artists":null}`)), Request: req}, nil
	})
	album := func(granted bool, artist string) {
		library := f.seedLibrary(t, granted)
		f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, library)
		media := f.seedMedia(t, library, "music")
		f.exec(`UPDATE media SET album_artist = $2 WHERE id = $1`, media, artist)
		f.seedFile(t, media, 1)
		f.exec(`INSERT INTO kids_library_permissions (user_id, library_id) VALUES ($1, $2)`, f.viewer, library)
	}
	album(true, "Visible Band")
	album(false, "Hidden Band")

	cases := []struct {
		name   string
		artist string
		kids   bool
		stored bool
	}{
		{"a name no library holds", "Made Up Name", false, false},
		{"an artist of a library without a grant", "Hidden Band", false, false},
		{"a visible artist in kids mode", "Visible Band", true, false},
		{"a visible artist", "visible band", false, true},
	}
	for _, tc := range cases {
		recorder := f.do(t, http.MethodGet, "/api/music/artist?name="+url.QueryEscape(tc.artist), "", f.viewerToken, tc.kids)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s answered %d: %s", tc.name, recorder.Code, recorder.Body.String())
		}
		var rows int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM artists WHERE name_key = $1`, metadata.ArtistKey(tc.artist)).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if (rows == 1) != tc.stored {
			t.Errorf("%s left %d artists rows after %d provider calls, want stored %v", tc.name, rows, calls.Load(), tc.stored)
		}
	}
}

func TestAnArtistPageOpenedOfflineStoresNothing(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM artists`) })
	library := f.seedLibrary(t, true)
	f.exec(`UPDATE libraries SET library_type = 'music' WHERE id = $1`, library)
	media := f.seedMedia(t, library, "music")
	f.exec(`UPDATE media SET album_artist = 'Offline Band' WHERE id = $1`, media)
	f.seedFile(t, media, 1)
	var calls atomic.Int32
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("dial tcp: no such host")
	})
	open := func() {
		if recorder := f.do(t, http.MethodGet, "/api/music/artist?name=Offline+Band", "", f.viewerToken, false); recorder.Code != http.StatusOK {
			t.Fatalf("the page answered %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	open()
	var rows int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM artists`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d artists stored without an answer, which hides them for a month: %v", rows, err)
	}
	first := calls.Load()
	open()
	if first == 0 || calls.Load() != first {
		t.Errorf("requests = %d, then %d, want the second open to wait for no timeout", first, calls.Load())
	}
}
