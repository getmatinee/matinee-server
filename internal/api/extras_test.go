// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for access to trailers and extras

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const extraTitleMarker = "Zebra Featurette"

func (f *authzFixture) seedExtra(t *testing.T, mediaID uuid.UUID, kind string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO media_extras (id, media_id, extra_type, title, file_path, duration_seconds)
		VALUES ($1, $2, $3, $4, $5, 120)`, id, mediaID, kind, extraTitleMarker, "movies/"+id.String()+"-"+kind+".mkv")
	return id
}

func mediaOfFile(t *testing.T, f *authzFixture, fileID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, fileID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestExtrasAreListedOnTheirTitleOnly(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	film := f.seedMedia(t, library, "movie")
	f.seedFile(t, film, 1)
	f.exec(`UPDATE media SET trailer_url = 'https://www.youtube.com/watch?v=abc' WHERE id = $1`, film)
	featurette := f.seedExtra(t, film, "featurette")
	trailer := f.seedExtra(t, film, "trailer")
	first, second := f.seedEpisodes(t, library)
	series := mediaOfFile(t, f, first)
	seriesExtra := f.seedExtra(t, series, "other")

	recorder := f.do(t, http.MethodGet, "/api/media/"+film.String()+"/extras", "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("extras answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var answer struct {
		TrailerURL *string `json:"trailer_url"`
		Extras     []struct {
			ID        string `json:"id"`
			ExtraType string `json:"extra_type"`
		} `json:"extras"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if len(answer.Extras) != 2 || answer.Extras[0].ID != trailer.String() || answer.Extras[1].ID != featurette.String() {
		t.Errorf("extras = %+v, want the trailer first and then the featurette", answer.Extras)
	}
	if answer.TrailerURL == nil || *answer.TrailerURL != "https://www.youtube.com/watch?v=abc" {
		t.Errorf("trailer_url = %v", answer.TrailerURL)
	}

	nowhere := []struct {
		name string
		path string
	}{
		{"the library list", "/api/media?library_id=" + library.String()},
		{"the series list", "/api/tv"},
		{"recently added", "/api/libraries/" + library.String() + "/recent"},
		{"search", "/api/search?q=Zebra"},
		{"the film detail", "/api/media/" + film.String()},
		{"Continue watching", "/api/playback/recent"},
		{"the next part after the film", "/api/playback/next/" + featurette.String()},
		{"the series episodes", "/api/tv/" + series.String() + "/seasons/1/episodes"},
	}
	for _, place := range nowhere {
		recorder := f.do(t, http.MethodGet, place.path, "", f.viewerToken, false)
		body := recorder.Body.String()
		for _, id := range []uuid.UUID{featurette, trailer, seriesExtra} {
			if strings.Contains(body, id.String()) {
				t.Errorf("%s lists extra %s: %s", place.name, id, body)
			}
		}
		if strings.Contains(body, extraTitleMarker) {
			t.Errorf("%s names an extra: %s", place.name, body)
		}
	}

	next := f.do(t, http.MethodGet, "/api/playback/next/"+first.String(), "", f.viewerToken, false)
	if !strings.Contains(next.Body.String(), second.String()) {
		t.Errorf("the next episode after the first is not the second: %s", next.Body.String())
	}

	if err := f.server.refreshLibraryStats(t.Context(), &library); err != nil {
		t.Fatal(err)
	}
	stats := f.do(t, http.MethodGet, "/api/libraries/"+library.String()+"/stats", "", f.adminToken, false)
	var counts struct {
		MediaCounts map[string]int `json:"media_counts"`
		Files       int            `json:"files"`
		Episodes    int            `json:"episodes"`
	}
	if err := json.Unmarshal(stats.Body.Bytes(), &counts); err != nil {
		t.Fatalf("stats %d: %s", stats.Code, stats.Body.String())
	}
	if counts.Files != 3 || counts.Episodes != 2 || counts.MediaCounts["movie"] != 1 || counts.MediaCounts["tv_series"] != 1 {
		t.Errorf("library statistics = %+v, want one film, one series, two episodes and three files", counts)
	}
}

// Playing an extra keeps no progress, so it never reaches Continue watching, the history or the statistics
func TestPlayingAnExtraLeavesNoTrace(t *testing.T) {
	f := newAuthzFixture(t)
	film := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	f.seedFile(t, film, 1)
	extra := f.seedExtra(t, film, "trailer")

	recorder := f.do(t, http.MethodPut, "/api/playback/state",
		`{"media_file_id": "`+extra.String()+`", "current_time_seconds": 100}`, f.viewerToken, false)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"reason":"extra"`) {
		t.Fatalf("a progress report on an extra answered %d: %s", recorder.Code, recorder.Body.String())
	}
	for _, table := range []string{"playback_state", "play_events"} {
		var n int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE user_id = $1`, f.viewer).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s holds %d rows for the viewer (%v)", table, n, err)
		}
	}
}

// An extra opens for exactly the people who may open its title, Kids mode included
func TestExtrasFollowTheAccessOfTheirTitle(t *testing.T) {
	f := newAuthzFixture(t)
	granted := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	foreign := f.seedMedia(t, f.seedLibrary(t, false), "movie")
	adult := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	f.exec(`UPDATE media SET certification_age = 18 WHERE id = $1`, adult)
	grantedExtra, foreignExtra, adultExtra := f.seedExtra(t, granted, "trailer"), f.seedExtra(t, foreign, "trailer"), f.seedExtra(t, adult, "trailer")

	cases := []struct {
		name  string
		media uuid.UUID
		extra uuid.UUID
		kids  bool
		want  bool
	}{
		{"a granted title shows its extra", granted, grantedExtra, false, true},
		{"an ungranted title hides its extra", foreign, foreignExtra, false, false},
		{"an adult title shows its extra outside Kids mode", adult, adultExtra, false, true},
		{"Kids mode hides the extra of an adult title", adult, adultExtra, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listed := f.do(t, http.MethodGet, "/api/media/"+tc.media.String()+"/extras", "", f.viewerToken, tc.kids)
			if got := listed.Code == http.StatusOK; got != tc.want {
				t.Errorf("the extras route answered %d", listed.Code)
			}
			state := f.do(t, http.MethodGet, "/api/playback/state/"+tc.extra.String(), "", f.viewerToken, tc.kids)
			if got := state.Code == http.StatusOK; got != tc.want {
				t.Errorf("the playback route answered %d for the extra", state.Code)
			}
		})
	}

	// Stream sessions, direct play and subtitles open a file through this lookup, so an extra resolves like a media file
	f.server.config.MediaPath = "/media"
	path, err := f.server.getMediaFilePath(grantedExtra)
	if err != nil || path != "/media/movies/"+grantedExtra.String()+"-trailer.mkv" {
		t.Errorf("the extra resolves to %q, %v", path, err)
	}
}

func (f *authzFixture) writeStill(t *testing.T, id uuid.UUID) string {
	t.Helper()
	path := transcode.ExtraStillPath(f.server.config.MetadataCachePath, id.String())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("\xff\xd8\xff"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Stills show what an extra contains, so one opens for exactly those who may play the extra and never through the artwork route
func TestExtraStillsFollowTheAccessOfTheirTitle(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MetadataCachePath = t.TempDir()
	granted := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	foreign := f.seedMedia(t, f.seedLibrary(t, false), "movie")
	adult := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	f.exec(`UPDATE media SET certification_age = 18 WHERE id = $1`, adult)
	grantedExtra, foreignExtra, adultExtra := f.seedExtra(t, granted, "trailer"), f.seedExtra(t, foreign, "trailer"), f.seedExtra(t, adult, "trailer")
	unrendered := f.seedExtra(t, granted, "featurette")
	stillPath := f.writeStill(t, grantedExtra)
	f.writeStill(t, foreignExtra)
	f.writeStill(t, adultExtra)

	listed := f.do(t, http.MethodGet, "/api/media/"+granted.String()+"/extras", "", f.viewerToken, false)
	var answer struct {
		Extras []struct {
			ID       string  `json:"id"`
			StillURL *string `json:"still_url"`
		} `json:"extras"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	urls := map[string]*string{}
	for _, extra := range answer.Extras {
		urls[extra.ID] = extra.StillURL
	}
	if url := urls[grantedExtra.String()]; url == nil || !strings.HasPrefix(*url, "/api/extras/"+grantedExtra.String()+"/still?v=") {
		t.Errorf("the rendered extra lists still_url %v", url)
	}
	if url := urls[unrendered.String()]; url != nil {
		t.Errorf("an extra without a still lists %q", *url)
	}

	viewer := f.assetToken(t, f.viewerToken)
	kids := f.assetToken(t, f.kidsViewerToken)
	still := func(id uuid.UUID, token string) int {
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/extras/"+id.String()+"/still?token="+token, nil))
		return recorder.Code
	}
	cases := []struct {
		name  string
		extra uuid.UUID
		token string
		want  int
	}{
		{"the viewer of the title sees the still", grantedExtra, viewer, http.StatusOK},
		{"an ungranted title hides it", foreignExtra, viewer, http.StatusNotFound},
		{"Kids mode hides the still of an adult title", adultExtra, kids, http.StatusNotFound},
		{"an extra without a still answers 404", unrendered, viewer, http.StatusNotFound},
		{"no token is refused", grantedExtra, "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		if got := still(tc.extra, tc.token); got != tc.want {
			t.Errorf("%s: answered %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := f.assetStatus(t, stillPath, viewer); got != http.StatusNotFound {
		t.Errorf("the artwork route served a still, answered %d", got)
	}
}

func TestMaintenanceRemovesTheStillsOfDeletedExtras(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MetadataCachePath = t.TempDir()
	film := f.seedMedia(t, f.seedLibrary(t, true), "movie")
	kept := f.writeStill(t, f.seedExtra(t, film, "trailer"))
	orphan := f.writeStill(t, uuid.New())
	f.server.cleanupExtraStills()
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the still of a live extra was removed: %v", err)
	}
	if _, err := os.Stat(orphan); err == nil {
		t.Error("the still of a deleted extra survived the sweep")
	}
}

func TestTheTrailerFollowsTheAccountLanguageAndTheServerSwitch(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	film := f.seedMedia(t, library, "movie")
	f.seedFile(t, film, 1)
	f.exec(`UPDATE media SET trailer_url = 'https://www.youtube.com/watch?v=en',
		trailers = '{"de":"https://www.youtube.com/watch?v=de","en":"https://www.youtube.com/watch?v=en"}', certification_age = 0 WHERE id = $1`, film)
	f.exec(`UPDATE users SET ui_language = 'de_CH' WHERE id = $1`, f.viewer)
	f.exec(`UPDATE users SET ui_language = 'fr_FR' WHERE id = $1`, f.admin)
	trailer := func(token string) string {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/media/"+film.String()+"/extras", "", token, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("extras answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var answer struct {
			TrailerURL *string `json:"trailer_url"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if answer.TrailerURL == nil {
			return ""
		}
		return *answer.TrailerURL
	}

	if got := trailer(f.viewerToken); got != "https://www.youtube.com/watch?v=de" {
		t.Errorf("the account in Bernese German got %q, want the German trailer", got)
	}
	if got := trailer(f.adminToken); got != "https://www.youtube.com/watch?v=en" {
		t.Errorf("the account in French got %q, want the trailer of the library language", got)
	}

	f.exec(`INSERT INTO kids_library_permissions (user_id, library_id) VALUES ($1, $2)`, f.viewer, library)
	inAppOnly := func(token string, kids bool) bool {
		t.Helper()
		recorder := f.do(t, http.MethodGet, "/api/media/"+film.String()+"/extras", "", token, kids)
		if recorder.Code != http.StatusOK {
			t.Fatalf("extras answered %d: %s", recorder.Code, recorder.Body.String())
		}
		var answer struct {
			InAppOnly *bool `json:"trailer_in_app_only"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if answer.InAppOnly == nil {
			t.Fatal("the answer carries no trailer_in_app_only")
		}
		return *answer.InAppOnly
	}
	if inAppOnly(f.viewerToken, false) {
		t.Error("outside Kids mode the trailer was kept in the app")
	}
	if !inAppOnly(f.viewerToken, true) {
		t.Error("in Kids mode the trailer may leave the app")
	}

	off := false
	settings := f.server.storedMetadataSettings()
	settings.OnlineTrailers = &off
	if err := f.server.persistMetadataSettings(settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'metadata'`) })
	if got := trailer(f.viewerToken); got != "" {
		t.Errorf("with online trailers off the answer carried %q", got)
	}
}
