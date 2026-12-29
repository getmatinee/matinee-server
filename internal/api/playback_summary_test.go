// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the poster progress summary, which has to agree with what Continue watching opens

package api

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (f *resumeFixture) summary(t *testing.T, ids ...string) map[string]PlaybackSummaryItem {
	t.Helper()
	body, err := json.Marshal(playbackSummaryRequest{MediaIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/playback/summary", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user_id", f.userID.String())
	f.server.postPlaybackSummary(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("summary answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var items []PlaybackSummaryItem
	if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode summary %q: %v", recorder.Body.String(), err)
	}
	byID := map[string]PlaybackSummaryItem{}
	for _, item := range items {
		byID[item.MediaID] = item
	}
	if len(byID) != len(items) {
		t.Fatalf("summary repeated an id: %s", recorder.Body.String())
	}
	return byID
}

func describeSummary(item PlaybackSummaryItem) string {
	file := "none"
	if item.CurrentFileID != nil {
		file = *item.CurrentFileID
	}
	return fmt.Sprintf("watched=%t in_progress=%t percent=%v file=%s", item.Watched, item.InProgress, item.ProgressPercent, file)
}

func TestPlaybackSummaryShowsTheEpisodeContinueWatchingOpens(t *testing.T) {
	cases := []struct {
		name        string
		steps       []watchStep
		wantWatched bool
		wantActive  bool
		wantPercent float64
		wantEpisode string
	}{
		{name: "a series nothing was played of reports nothing"},
		{
			name:        "the episode after a finished one reports its own share",
			steps:       []watchStep{{"S1E1", resumeEpisodeDuration, true, 2}, {"S1E2", 1800, false, 1}},
			wantActive:  true,
			wantPercent: 50,
			wantEpisode: "S1E2",
		},
		{
			name:        "an older episode that got further does not win over the newest report",
			steps:       []watchStep{{"S1E2", 3000, false, 10}, {"S1E1", 900, false, 1}},
			wantActive:  true,
			wantPercent: 25,
			wantEpisode: "S1E1",
		},
		{
			name:        "a finished newest report hands over to the next episode at zero",
			steps:       []watchStep{{"S1E2", 1800, false, 10}, {"S1E1", resumeEpisodeDuration, true, 1}},
			wantEpisode: "S1E2",
		},
		{
			name: "a series watched to the end is watched",
			steps: []watchStep{
				{"S1E1", resumeEpisodeDuration, true, 3},
				{"S1E2", resumeEpisodeDuration, true, 2},
				{"S2E1", resumeEpisodeDuration, true, 1},
			},
			wantWatched: true,
			wantPercent: 100,
		},
		{
			name:        "a position under the resume minimum is not in progress",
			steps:       []watchStep{{"S1E1", 20, false, 1}},
			wantEpisode: "S1E1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newResumeFixture(t)
			f.apply(t, tc.steps)

			item := f.summary(t, f.mediaID.String())[f.mediaID.String()]
			want := PlaybackSummaryItem{Watched: tc.wantWatched, InProgress: tc.wantActive, ProgressPercent: tc.wantPercent}
			if tc.wantEpisode != "" {
				file := f.files[tc.wantEpisode].String()
				want.CurrentFileID = &file
			}
			if got := describeSummary(item); got != describeSummary(want) {
				t.Errorf("summary %s, want %s, the file of %s", got, describeSummary(want), cmp.Or(tc.wantEpisode, "no episode"))
			}
		})
	}
}

func TestPlaybackSummaryAnswersOnlyWhatTheCallerMaySee(t *testing.T) {
	f := newResumeFixture(t)
	f.apply(t, []watchStep{{"S1E1", 1800, false, 1}})
	foreignLibrary, foreignMedia := uuid.New(), uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'summary-foreign', 'movie')`, foreignLibrary)
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Foreign', 'movie')`, foreignMedia, foreignLibrary)
	foreignFile := uuid.New()
	f.exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, 'movies/summary-foreign.mkv', 3600)`,
		foreignFile, foreignMedia)
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at)
	        VALUES ($1, $2, 1800, FALSE, NOW(), NOW())`, f.userID, foreignFile)
	t.Cleanup(func() {
		_, _ = f.server.db.Exec(`DELETE FROM media WHERE id = $1`, foreignMedia)
		_, _ = f.server.db.Exec(`DELETE FROM libraries WHERE id = $1`, foreignLibrary)
	})

	items := f.summary(t, "not-a-uuid", foreignMedia.String(), f.mediaID.String())
	if len(items) != 2 {
		t.Fatalf("summary answered %d entries, want the malformed id dropped: %v", len(items), items)
	}
	foreign, ok := items[foreignMedia.String()]
	if !ok || foreign != (PlaybackSummaryItem{MediaID: foreignMedia.String()}) {
		t.Errorf("an ungranted title reported %s, want a zero entry", describeSummary(foreign))
	}
	if own := items[f.mediaID.String()]; !own.InProgress || own.ProgressPercent != 50 {
		t.Errorf("the granted series reported %s next to a foreign id, want 50 percent", describeSummary(own))
	}
}

func TestPlaybackSummaryMeasuresAnAudiobookAcrossTheWholeBook(t *testing.T) {
	f := newResumeFixture(t)
	var libraryID uuid.UUID
	if err := f.server.db.QueryRow(`SELECT library_id FROM media WHERE id = $1`, f.mediaID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	book := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Summary Book', 'audiobook')`, book, libraryID)
	t.Cleanup(func() { _, _ = f.server.db.Exec(`DELETE FROM media WHERE id = $1`, book) })
	chapters := make([]uuid.UUID, 4)
	for i := range chapters {
		chapters[i] = uuid.New()
		f.exec(`INSERT INTO media_files (id, media_id, file_path, track_number, duration_seconds) VALUES ($1, $2, $3, $4, 1000)`,
			chapters[i], book, fmt.Sprintf("audio/summary-book/%02d.mp3", i+1), i+1)
	}
	// Reports flag a chapter watched before its end, and the finished chapter still counts in full
	for i, position := range []float64{900, 500} {
		f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at)
		        VALUES ($1, $2, $3, $4, NOW(), NOW())`, f.userID, chapters[i], position, i == 0)
	}

	item := f.summary(t, book.String())[book.String()]
	if !item.InProgress || item.Watched || item.ProgressPercent != 37.5 {
		t.Errorf("the book reported %s, want the watched chapter in full and half the next, 1500 of 4000 seconds as 37.5 percent", describeSummary(item))
	}
	if item.CurrentFileID == nil || *item.CurrentFileID != chapters[1].String() {
		t.Errorf("the book continues at %s, want the second chapter", describeSummary(item))
	}
}
