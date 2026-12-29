// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the rule that decides where a series continues

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const resumeEpisodeDuration = 3600

type resumeFixture struct {
	server  *Server
	userID  uuid.UUID
	mediaID uuid.UUID
	files   map[string]uuid.UUID
	exec    func(query string, args ...any)
}

// S1E1, S1E2 and S2E1 is the smallest series that tells the three competing rules apart
func newResumeFixture(t *testing.T) *resumeFixture {
	t.Helper()
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)

	server := &Server{db: db}
	server.serverSettings.set(models.ServerSettings{
		MinResumeSeconds:        60,
		WatchedThresholdPercent: 90,
	})

	userID, libraryID, mediaID := uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		userID, "resume-"+userID.String(), userID.String()+"@example.test")
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'resume-scratch', 'tv')`, libraryID)
	exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, userID)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Resume Title', 'tv_series')`,
		mediaID, libraryID)

	seriesID := uuid.New()
	exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID)
	files := map[string]uuid.UUID{}
	for _, season := range []struct {
		number   int
		episodes []int
	}{{1, []int{1, 2}}, {2, []int{1}}} {
		seasonID := uuid.New()
		exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, $3)`,
			seasonID, seriesID, season.number)
		for _, episode := range season.episodes {
			fileID := uuid.New()
			label := fmt.Sprintf("S%dE%d", season.number, episode)
			exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, $4)`,
				fileID, mediaID, "tv/resume/"+label+".mkv", resumeEpisodeDuration)
			exec(`INSERT INTO tv_episodes (season_id, episode_number, title, media_file_id) VALUES ($1, $2, $3, $4)`,
				seasonID, episode, "Resume "+label, fileID)
			files[label] = fileID
		}
	}

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM playback_state WHERE user_id = $1`, userID)
		_, _ = db.Exec(`DELETE FROM tv_episodes WHERE media_file_id IN (SELECT id FROM media_files WHERE media_id = $1)`, mediaID)
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
		_, _ = db.Exec(`DELETE FROM users WHERE id = $1`, userID)
	})

	return &resumeFixture{server: server, userID: userID, mediaID: mediaID, files: files, exec: exec}
}

// Ago orders the history, since the newest report is what the series anchors on
type watchStep struct {
	label      string
	position   float64
	watched    bool
	minutesAgo int
}

func (f *resumeFixture) apply(t *testing.T, steps []watchStep) {
	t.Helper()
	for _, step := range steps {
		fileID, ok := f.files[step.label]
		if !ok {
			t.Fatalf("unknown episode %q", step.label)
		}
		playedAt := time.Now().UTC().Add(-time.Duration(step.minutesAgo) * time.Minute)
		f.exec(`
			INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched,
				last_played_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $5)
		`, f.userID, fileID, step.position, step.watched, playedAt)
	}
}

func (f *resumeFixture) resume(t *testing.T, mediaID uuid.UUID) (*httptest.ResponseRecorder, seriesResumeResponse) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/series/"+mediaID.String()+"/resume", nil)
	c.Params = gin.Params{{Key: "id", Value: mediaID.String()}}
	c.Set("user_id", f.userID.String())
	f.server.getSeriesResume(c)

	var answer seriesResumeResponse
	if recorder.Code == http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatalf("decode answer %q: %v", recorder.Body.String(), err)
		}
	}
	return recorder, answer
}

func TestSeriesResumeFollowsContinueWatching(t *testing.T) {
	cases := []struct {
		name         string
		steps        []watchStep
		wantStatus   string
		wantEpisode  string
		wantPosition float64
	}{
		{
			name:         "a series nothing was played of starts at its first episode",
			wantStatus:   resumeStatusStart,
			wantEpisode:  "S1E1",
			wantPosition: 0,
		},
		{
			name:         "a half-watched episode comes back at the position it reached",
			steps:        []watchStep{{"S1E1", 600, false, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S1E1",
			wantPosition: 600,
		},
		{
			name:         "a position below the resume threshold reads as the start of the episode",
			steps:        []watchStep{{"S1E1", 20, false, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S1E1",
			wantPosition: 0,
		},
		{
			name:         "a finished episode hands over to the one after it",
			steps:        []watchStep{{"S1E1", resumeEpisodeDuration, true, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S1E2",
			wantPosition: 0,
		},
		{
			name:         "the handover crosses into the next season",
			steps:        []watchStep{{"S1E1", resumeEpisodeDuration, true, 2}, {"S1E2", resumeEpisodeDuration, true, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S2E1",
			wantPosition: 0,
		},
		{
			name:         "an episode already finished further on is stepped over",
			steps:        []watchStep{{"S1E2", resumeEpisodeDuration, true, 2}, {"S1E1", resumeEpisodeDuration, true, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S2E1",
			wantPosition: 0,
		},
		{
			name:         "an episode the viewer skipped is not offered again",
			steps:        []watchStep{{"S1E2", resumeEpisodeDuration, true, 1}},
			wantStatus:   resumeStatusResume,
			wantEpisode:  "S2E1",
			wantPosition: 0,
		},
		{
			name: "a series watched to the end says so",
			steps: []watchStep{
				{"S1E1", resumeEpisodeDuration, true, 3},
				{"S1E2", resumeEpisodeDuration, true, 2},
				{"S2E1", resumeEpisodeDuration, true, 1},
			},
			wantStatus: resumeStatusCompleted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newResumeFixture(t)
			f.apply(t, tc.steps)

			recorder, answer := f.resume(t, f.mediaID)
			if recorder.Code != http.StatusOK {
				t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
			}
			if answer.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", answer.Status, tc.wantStatus)
			}
			if tc.wantEpisode == "" {
				if answer.MediaFileID != nil {
					t.Errorf("a finished series still offered %q", *answer.MediaFileID)
				}
				return
			}
			if answer.MediaFileID == nil {
				t.Fatalf("no file to play, want %s: %s", tc.wantEpisode, recorder.Body.String())
			}
			if want := f.files[tc.wantEpisode].String(); *answer.MediaFileID != want {
				t.Errorf("plays %s, want %s", *answer.MediaFileID, tc.wantEpisode)
			}
			if answer.PositionSeconds != tc.wantPosition {
				t.Errorf("position = %v, want %v", answer.PositionSeconds, tc.wantPosition)
			}
			if answer.EpisodeID == nil || answer.SeasonNumber == nil || answer.EpisodeNumber == nil {
				t.Errorf("the answer carries no episode identity: %s", recorder.Body.String())
			}
		})
	}
}

// After a finished episode both endpoints must name the same successor
func TestSeriesResumeAgreesWithContinueWatching(t *testing.T) {
	f := newResumeFixture(t)
	f.apply(t, []watchStep{{"S1E2", resumeEpisodeDuration, true, 1}})

	_, answer := f.resume(t, f.mediaID)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/recent", nil)
	c.Set("user_id", f.userID.String())
	f.server.getRecentPlayback(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("continue watching answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var items []struct {
		MediaID     string `json:"media_id"`
		MediaFileID string `json:"media_file_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode continue watching %q: %v", recorder.Body.String(), err)
	}
	var continueWith string
	for _, item := range items {
		if item.MediaID == f.mediaID.String() {
			continueWith = item.MediaFileID
		}
	}
	if continueWith == "" {
		t.Fatalf("continue watching dropped the series: %s", recorder.Body.String())
	}
	if answer.MediaFileID == nil || *answer.MediaFileID != continueWith {
		t.Errorf("the endpoints disagree: resume %v, continue watching %s", answer.MediaFileID, continueWith)
	}
}

func TestSeriesResumeRefusesWhatTheUserMayNotSee(t *testing.T) {
	t.Run("a series in a library the user was never granted", func(t *testing.T) {
		f := newResumeFixture(t)
		foreignLibrary, foreignMedia := uuid.New(), uuid.New()
		f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'resume-foreign', 'tv')`, foreignLibrary)
		f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Foreign', 'tv_series')`,
			foreignMedia, foreignLibrary)
		t.Cleanup(func() {
			_, _ = f.server.db.Exec(`DELETE FROM media WHERE id = $1`, foreignMedia)
			_, _ = f.server.db.Exec(`DELETE FROM libraries WHERE id = $1`, foreignLibrary)
		})

		recorder, _ := f.resume(t, foreignMedia)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("answered %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
		}
	})

	t.Run("a media item that is no series at all", func(t *testing.T) {
		f := newResumeFixture(t)
		f.exec(`UPDATE media SET media_type = 'movie' WHERE id = $1`, f.mediaID)

		recorder, _ := f.resume(t, f.mediaID)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("answered %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
		}
	})
}
