// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for what an episode that arrives late does to Recently added and Continue watching

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const day = 24 * time.Hour

type agedSeries struct {
	*authzFixture
	library, media, series uuid.UUID
}

func (f *authzFixture) seedAgedTitle(t *testing.T, library uuid.UUID, mediaType, title string, ago time.Duration) uuid.UUID {
	t.Helper()
	media := f.seedMedia(t, library, mediaType)
	f.exec(`UPDATE media SET title = $2, created_at = $3 WHERE id = $1`, media, title, time.Now().UTC().Add(-ago))
	return media
}

func (f *authzFixture) seedAgedSeries(t *testing.T, library uuid.UUID, title string, ago time.Duration) agedSeries {
	t.Helper()
	s := agedSeries{authzFixture: f, library: library, media: f.seedAgedTitle(t, library, "tv_series", title, ago), series: uuid.New()}
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, s.series, s.media)
	return s
}

// The file and its episode arrive on the same day, two episodes to a season
func (s agedSeries) addSeason(t *testing.T, number int, ago time.Duration) (first, second uuid.UUID) {
	t.Helper()
	season, added := uuid.New(), time.Now().UTC().Add(-ago)
	s.exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, $3)`, season, s.series, number)
	var files [2]uuid.UUID
	for i := range files {
		files[i] = s.seedFile(t, s.media, number*10+i)
		s.exec(`UPDATE media_files SET created_at = $2 WHERE id = $1`, files[i], added)
		s.exec(`INSERT INTO tv_episodes (season_id, episode_number, title, media_file_id, created_at) VALUES ($1, $2, 'Episode', $3, $4)`,
			season, i+1, files[i], added)
	}
	return files[0], files[1]
}

func (f *authzFixture) watch(file uuid.UUID, watched bool, played, recorded time.Duration) {
	now := time.Now().UTC()
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, created_at) VALUES ($1, $2, 1800, $3, $4, $5)`,
		f.viewer, file, watched, now.Add(-played), now.Add(-recorded))
}

func TestASeriesIsRecentlyAddedAgainWhenAnEpisodeArrives(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	grown := f.seedAgedSeries(t, library, "Grown", 200*day)
	grown.addSeason(t, 1, 200*day)
	replaced := f.seedAgedSeries(t, library, "Replaced", 150*day)
	file, _ := replaced.addSeason(t, 1, 150*day)
	fresh := f.seedAgedSeries(t, library, "Fresh", 10*day)
	fresh.addSeason(t, 1, 10*day)
	f.seedAgedSeries(t, library, "Empty", 100*day)

	listed := func(path string) string {
		t.Helper()
		recorder := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s answered %d: %s", path, recorder.Code, recorder.Body)
		}
		var body struct {
			Media []struct {
				Title string `json:"title"`
			} `json:"media"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, media := range body.Media {
			titles = append(titles, media.Title)
		}
		return strings.Join(titles, " ")
	}
	routes := []string{
		"/api/libraries/" + library.String() + "/recent",
		"/api/media?library_id=" + library.String() + "&sort=created_at&order=desc",
		"/api/media?type=tv_series&library_id=" + library.String(),
		"/api/tv?library_id=" + library.String(),
	}
	expect := func(when, want string) {
		t.Helper()
		for _, route := range routes {
			if got := listed(route); got != want {
				t.Errorf("%s, %s lists %q, want %q", when, route, got, want)
			}
		}
	}

	next := f.seedFile(t, replaced.media, 99)
	f.exec(`UPDATE tv_episodes SET media_file_id = $2, updated_at = NOW() WHERE media_file_id = $1`, file, next)
	expect("after a better file", "Fresh Empty Replaced Grown")

	grown.addSeason(t, 2, day)
	expect("after a new season", "Grown Fresh Empty Replaced")
}

func TestFilmsKeepTheOrderTheyWereAddedIn(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	f.seedAgedTitle(t, library, "movie", "Old", 20*day)
	f.seedAgedTitle(t, library, "movie", "New", 2*day)
	f.seedAgedTitle(t, library, "movie", "Middle", 10*day)
	for _, query := range []string{"", "&type=movie"} {
		if got := f.listedTitles(t, "/api/media?library_id="+library.String()+query); !slices.Equal(got, []string{"New", "Middle", "Old"}) {
			t.Errorf("the films%s are listed as %v", query, got)
		}
	}
}

func TestAnArrivedEpisodeBringsBackOnlyASeriesTheViewerWasDoneWith(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, s agedSeries, second uuid.UUID)
		arrival time.Duration
		back    bool
	}{
		{"finished long ago", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, true, 200*day, 200*day) }, day, true},
		{"up to date last week", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, true, 10*day, 10*day) }, day, true},
		{"finished before Matinee and imported", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, true, 600*day, 90*day) }, day, true},
		{"removed from the row before it was finished", func(_ *testing.T, s agedSeries, second uuid.UUID) {
			s.watch(second, true, 200*day, 200*day)
			s.exec(`INSERT INTO continue_hidden (user_id, media_id, hidden_at) VALUES ($1, $2, $3)`, s.viewer, s.media, time.Now().UTC().Add(-250*day))
		}, day, true},
		{"never watched", func(*testing.T, agedSeries, uuid.UUID) {}, day, false},
		{"stopped halfway through an episode", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, false, 200*day, 200*day) }, day, false},
		{"stopped with an episode left", func(_ *testing.T, s agedSeries, second uuid.UUID) {
			s.exec(`INSERT INTO playback_state (user_id, media_file_id, watched, last_played_at, created_at)
				SELECT $1, media_file_id, TRUE, $3, $3 FROM tv_episodes WHERE episode_number = 1 AND season_id = (SELECT season_id FROM tv_episodes WHERE media_file_id = $2)`,
				s.viewer, second, time.Now().UTC().Add(-200*day))
		}, day, false},
		{"history imported after the season arrived", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, true, 600*day, 0) }, day, false},
		{"arrived more than sixty days ago", func(_ *testing.T, s agedSeries, second uuid.UUID) { s.watch(second, true, 200*day, 200*day) }, 70 * day, false},
		{"newest videos first", func(_ *testing.T, s agedSeries, second uuid.UUID) {
			s.watch(second, true, 200*day, 200*day)
			s.exec(`UPDATE libraries SET newest_first = TRUE WHERE id = $1`, s.library)
		}, day, false},
		{"removed after the season arrived", func(_ *testing.T, s agedSeries, second uuid.UUID) {
			s.watch(second, true, 200*day, 200*day)
			s.exec(`INSERT INTO continue_hidden (user_id, media_id, hidden_at) VALUES ($1, $2, NOW())`, s.viewer, s.media)
		}, day, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &orderFixture{authzFixture: newAuthzFixture(t)}
			f.server.serverSettings.set(testPlaybackSettings())
			library := f.seedLibrary(t, true)
			s := f.seedAgedSeries(t, library, "Series", 300*day)
			_, second := s.addSeason(t, 1, 300*day)
			film := f.seedFile(t, f.seedAgedTitle(t, f.seedLibrary(t, true), "movie", "Film", 300*day), 1)
			f.watch(film, false, 2*day, 2*day)
			tc.prepare(t, s, second)
			arrived, _ := s.addSeason(t, 2, tc.arrival)

			var row []struct {
				File    string `json:"media_file_id"`
				Season  int    `json:"season_number"`
				Episode int    `json:"episode_number"`
			}
			f.read(t, http.MethodGet, "/api/playback/recent", "", &row)
			if !tc.back {
				if len(row) != 1 || row[0].File != film.String() {
					t.Fatalf("the row holds %+v, want the film alone", row)
				}
				return
			}
			if len(row) != 2 || row[0].File != arrived.String() || row[0].Season != 2 || row[0].Episode != 1 {
				t.Fatalf("the row holds %+v, want the first episode of season 2 in front of the film", row)
			}
		})
	}
}
