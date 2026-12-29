// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a library with its newest videos on top is listed, played on and continued in that order, beside a normal series

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
)

type orderedSeries struct {
	media uuid.UUID
	files map[string]uuid.UUID
}

type orderFixture struct {
	*authzFixture
	channel, series orderedSeries
}

func newOrderFixture(t *testing.T) *orderFixture {
	t.Helper()
	f := &orderFixture{authzFixture: newAuthzFixture(t)}
	f.server.serverSettings.set(testPlaybackSettings())
	f.channel, f.series = f.seedYears(t), f.seedYears(t)
	f.exec(`UPDATE libraries SET newest_first = TRUE WHERE id = (SELECT library_id FROM media WHERE id = $1)`, f.channel.media)
	return f
}

func (f *orderFixture) seedYears(t *testing.T) orderedSeries {
	t.Helper()
	media := f.seedMedia(t, f.seedLibrary(t, true), "tv_series")
	made := orderedSeries{media: media, files: map[string]uuid.UUID{}}
	series := uuid.New()
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, series, media)
	for _, year := range []int{2025, 2026} {
		season := uuid.New()
		f.exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, $3)`, season, series, year)
		for number := 1; number <= 2; number++ {
			file := f.seedFile(t, media, year*10+number)
			f.exec(`INSERT INTO tv_episodes (season_id, episode_number, title, media_file_id) VALUES ($1, $2, 'Video', $3)`, season, number, file)
			made.files[fmt.Sprintf("%d/%d", year, number)] = file
		}
	}
	return made
}

func (o orderedSeries) name(file string) string {
	for name, id := range o.files {
		if id.String() == file {
			return name
		}
	}
	return file
}

func (f *orderFixture) read(t *testing.T, method, path, body string, into any) {
	t.Helper()
	got := f.do(t, method, path, body, f.viewerToken, false)
	if got.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", path, got.Code, got.Body)
	}
	if err := json.Unmarshal(got.Body.Bytes(), into); err != nil {
		t.Fatalf("%s: %v in %s", path, err, got.Body)
	}
}

type listedSeason struct {
	Number   int `json:"season_number"`
	Episodes []struct {
		Number int `json:"episode_number"`
	} `json:"episodes"`
}

func TestTheNewestVideoIsOnTopOnlyWhereTheLibrarySaysSo(t *testing.T) {
	f := newOrderFixture(t)
	for _, tc := range []struct {
		name        string
		series      orderedSeries
		newestFirst bool
		years       []int
		episodes    []int
	}{
		{"channel", f.channel, true, []int{2026, 2025}, []int{2, 1}},
		{"series", f.series, false, []int{2025, 2026}, []int{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/tv/" + tc.series.media.String()
			var detail struct {
				NewestFirst bool           `json:"newest_first"`
				Seasons     []listedSeason `json:"seasons"`
			}
			f.read(t, http.MethodGet, path, "", &detail)
			var media struct {
				NewestFirst bool `json:"newest_first"`
			}
			f.read(t, http.MethodGet, "/api/media/"+tc.series.media.String(), "", &media)
			if detail.NewestFirst != tc.newestFirst || media.NewestFirst != tc.newestFirst {
				t.Errorf("newest_first is %v for the series and %v for the title, want %v", detail.NewestFirst, media.NewestFirst, tc.newestFirst)
			}
			var alone listedSeason
			var seasons []listedSeason
			f.read(t, http.MethodGet, path+"/seasons", "", &seasons)
			f.read(t, http.MethodGet, path+"/seasons/2025/episodes", "", &alone.Episodes)
			for source, list := range map[string][]listedSeason{"detail": detail.Seasons, "seasons": seasons} {
				var years []int
				for _, season := range list {
					years = append(years, season.Number)
				}
				if !slices.Equal(years, tc.years) {
					t.Errorf("%s lists %v, want %v", source, years, tc.years)
				}
			}
			for _, season := range append(detail.Seasons, alone) {
				var numbers []int
				for _, episode := range season.Episodes {
					numbers = append(numbers, episode.Number)
				}
				if !slices.Equal(numbers, tc.episodes) {
					t.Errorf("%d lists %v, want %v", season.Number, numbers, tc.episodes)
				}
			}
		})
	}
}

func TestNextAndPreviousFollowTheListAcrossTheYears(t *testing.T) {
	f := newOrderFixture(t)
	for _, tc := range []struct {
		name   string
		series orderedSeries
		list   []string
	}{
		{"channel", f.channel, []string{"2026/2", "2026/1", "2025/2", "2025/1", ""}},
		{"series", f.series, []string{"2025/1", "2025/2", "2026/1", "2026/2", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			neighbor := func(key, from string) string {
				var answer map[string]*adjacentPlayable
				f.read(t, http.MethodGet, "/api/playback/"+key+"/"+tc.series.files[from].String(), "", &answer)
				if answer[key] == nil {
					return ""
				}
				return tc.series.name(answer[key].MediaFileID)
			}
			previous := ""
			for i, from := range tc.list[:len(tc.list)-1] {
				if got := neighbor("next", from); got != tc.list[i+1] {
					t.Errorf("after %s comes %q, want %q", from, got, tc.list[i+1])
				}
				if got := neighbor("prev", from); got != previous {
					t.Errorf("before %s comes %q, want %q", from, got, previous)
				}
				previous = from
			}
		})
	}
}

func TestEveryPlaceContinuesAChannelDownItsList(t *testing.T) {
	for _, tc := range []struct {
		name            string
		watched         []string
		channel, series string
	}{
		{"nothing played yet", nil, "2026/2", "2025/1"},
		{"within a year", []string{"2026/2"}, "2026/1", ""},
		{"over the year's end", []string{"2026/1"}, "2025/2", "2026/2"},
		{"past a video already seen", []string{"2025/2", "2026/1"}, "2025/1", "2026/2"},
		{"the end of the list", []string{"2025/1"}, "", "2025/2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOrderFixture(t)
			for _, series := range []orderedSeries{f.channel, f.series} {
				for i, name := range tc.watched {
					f.exec(fmt.Sprintf(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at)
						VALUES ($1, $2, 3600, TRUE, NOW() - INTERVAL '%d minutes')`, 30-i), f.viewer, series.files[name])
				}
			}
			var recent []struct {
				MediaID string `json:"media_id"`
				File    string `json:"media_file_id"`
			}
			f.read(t, http.MethodGet, "/api/playback/recent", "", &recent)
			var summaries []PlaybackSummaryItem
			f.read(t, http.MethodPost, "/api/playback/summary", fmt.Sprintf(`{"media_ids":[%q,%q]}`, f.channel.media, f.series.media), &summaries)

			for _, want := range []struct {
				kind   string
				series orderedSeries
				file   string
			}{{"channel", f.channel, tc.channel}, {"series", f.series, tc.series}} {
				var resume seriesResumeResponse
				f.read(t, http.MethodGet, "/api/playback/series/"+want.series.media.String()+"/resume", "", &resume)
				got := ""
				if resume.MediaFileID != nil {
					got = want.series.name(*resume.MediaFileID)
				}
				if got != want.file {
					t.Errorf("the %s resumes at %q, want %q", want.kind, got, want.file)
				}
				if tc.watched == nil {
					continue
				}
				row, poster := "", ""
				for _, item := range recent {
					if item.MediaID == want.series.media.String() {
						row = want.series.name(item.File)
					}
				}
				for _, item := range summaries {
					if item.MediaID == want.series.media.String() && item.CurrentFileID != nil {
						poster = want.series.name(*item.CurrentFileID)
					}
				}
				if row != want.file || poster != want.file {
					t.Errorf("the %s continues at %q in the row and %q on its poster, want %q", want.kind, row, poster, want.file)
				}
			}
		})
	}
}
