// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for clients that still hold the id of a file another version replaced, and for the parts of a split episode

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

// The state after a scan that found a better version of the first episode and dropped the row of the old file
func seedReplacedEpisode(t *testing.T) (f *authzFixture, old, current, next uuid.UUID) {
	t.Helper()
	f = newAuthzFixture(t)
	f.server.serverSettings.set(testPlaybackSettings())
	current, next = f.seedEpisodes(t, f.seedLibrary(t, true))
	old = uuid.New()
	f.exec(`INSERT INTO replaced_files (old_file_id, media_file_id) VALUES ($1, $2)`, old, current)
	return f, old, current, next
}

func (f *authzFixture) position(t *testing.T, fileID uuid.UUID) float64 {
	t.Helper()
	var position float64
	if err := f.db.QueryRow(`SELECT COALESCE(MAX(current_time_seconds), -1) FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.viewer, fileID).Scan(&position); err != nil {
		t.Fatal(err)
	}
	return position
}

func TestTheIdOfAReplacedFileActsOnItsSuccessor(t *testing.T) {
	f, old, current, next := seedReplacedEpisode(t)

	put := func(id uuid.UUID, attempt string, at float64) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"media_file_id": id, "current_time_seconds": at, "attempt_id": attempt})
		if got := f.do(t, http.MethodPut, "/api/playback/state", string(body), f.viewerToken, false); got.Code != http.StatusOK {
			t.Fatalf("report answered %d: %s", got.Code, got.Body.String())
		}
	}
	earlier := f.server.registerPlaybackAttempt(f.viewer.String(), old.String())
	attempt := f.server.registerPlaybackAttempt(f.viewer.String(), old.String())
	put(old, earlier, 100)
	if got := f.position(t, current); got != -1 {
		t.Errorf("an attempt that had ended before the scan moved the position to %v", got)
	}
	put(old, attempt, 700)
	if got := f.position(t, current); got != 700 {
		t.Errorf("a report for the old file left the new one at %v, want 700", got)
	}
	put(current, f.server.registerPlaybackAttempt(f.viewer.String(), current.String()), 800)
	put(old, attempt, 900)
	if got := f.position(t, current); got != 800 {
		t.Errorf("a report of the earlier attempt moved the position to %v", got)
	}

	// Two reports within one millisecond tie, and the stored one stays
	f.exec(`UPDATE playback_state SET last_played_at = NOW() - INTERVAL '1 hour' WHERE media_file_id = $1`, current)
	batch := `{"entries":[{"media_file_id":"` + old.String() + `","current_time_seconds":1200,"client_timestamp":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}]}`
	if got := f.do(t, http.MethodPost, "/api/playback/state/batch", batch, f.viewerToken, false); got.Code != http.StatusOK || f.position(t, current) != 1200 {
		t.Errorf("offline progress answered %d %s and left the position at %v", got.Code, got.Body.String(), f.position(t, current))
	}

	for path, want := range map[string]string{
		"/api/playback/state/": `1200`,
		"/api/playback/next/":  next.String(),
	} {
		if got := f.do(t, http.MethodGet, path+old.String(), "", f.viewerToken, false); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), want) {
			t.Errorf("%s of the old file answered %d: %s", path, got.Code, got.Body.String())
		}
	}
	got := f.do(t, http.MethodPost, "/api/downloads/estimate", `{"media_file_ids":["`+old.String()+`"]}`, f.viewerToken, false)
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"`+old.String()+`"`) {
		t.Errorf("a waiting download of the old file answered %d: %s", got.Code, got.Body.String())
	}
}

func TestTheIdOfAReplacedFileOpensNothingNew(t *testing.T) {
	f := newAuthzFixture(t)
	hidden, _ := f.seedEpisodes(t, f.seedLibrary(t, false))
	old := uuid.New()
	f.exec(`INSERT INTO replaced_files (old_file_id, media_file_id) VALUES ($1, $2)`, old, hidden)
	for _, path := range []string{"/api/playback/state/", "/api/playback/next/", "/api/downloads/status/"} {
		if got := f.do(t, http.MethodGet, path+old.String(), "", f.viewerToken, false); got.Code == http.StatusOK && strings.Contains(got.Body.String(), "episode_id") {
			t.Errorf("%s answered %d for a library the user may not see: %s", path, got.Code, got.Body.String())
		}
	}
	if got := f.do(t, http.MethodGet, "/api/playback/next/"+old.String(), "", f.viewerToken, false); got.Code != http.StatusNotFound {
		t.Errorf("next answered %d, want 404", got.Code)
	}
}

type splitEpisode struct {
	*authzFixture
	media, first, second, following uuid.UUID
}

// Episode 1 is split across two files, and episode 2 follows it
func seedSplitEpisode(t *testing.T) splitEpisode {
	t.Helper()
	f := newAuthzFixture(t)
	f.server.serverSettings.set(testPlaybackSettings())
	first, following := f.seedEpisodes(t, f.seedLibrary(t, true))
	var media, episode uuid.UUID
	if err := f.db.QueryRow(`SELECT mf.media_id, te.id FROM media_files mf JOIN tv_episodes te ON te.media_file_id = mf.id WHERE mf.id = $1`, first).Scan(&media, &episode); err != nil {
		t.Fatal(err)
	}
	second := f.seedFile(t, media, 9)
	f.exec(`INSERT INTO tv_episode_parts (media_file_id, episode_id, part_number) VALUES ($1, $2, 2)`, second, episode)
	return splitEpisode{f, media, first, second, following}
}

func (f splitEpisode) get(t *testing.T, path string, into any) {
	t.Helper()
	got := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
	if got.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", path, got.Code, got.Body.String())
	}
	if err := json.Unmarshal(got.Body.Bytes(), into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func TestNextAndPreviousStepThroughTheFilesOfASplitEpisode(t *testing.T) {
	f := seedSplitEpisode(t)
	for _, tc := range []struct {
		name, key  string
		from, want uuid.UUID
		part       int
	}{
		{"the second half follows the first", "next", f.first, f.second, 2},
		{"the next episode follows the second half", "next", f.second, f.following, 0},
		{"the first half comes before the second", "prev", f.second, f.first, 1},
		{"back from the next episode starts the split one", "prev", f.following, f.first, 0},
	} {
		var got map[string]*adjacentPlayable
		f.get(t, "/api/playback/"+tc.key+"/"+tc.from.String(), &got)
		neighbor := got[tc.key]
		if neighbor == nil || neighbor.MediaFileID != tc.want.String() || neighbor.PartNumber != tc.part {
			t.Errorf("%s: got %+v", tc.name, neighbor)
			continue
		}
		if tc.part > 0 && (neighbor.PartCount != 2 || neighbor.EpisodeNumber != 1 || neighbor.MediaID != f.media.String()) {
			t.Errorf("%s: the part lost its episode: %+v", tc.name, neighbor)
		}
	}
}

func (f splitEpisode) watch(t *testing.T, file uuid.UUID, watched bool, position float64, ago time.Duration) {
	t.Helper()
	at := time.Now().UTC().Add(-ago)
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (user_id, media_file_id) DO UPDATE SET current_time_seconds = EXCLUDED.current_time_seconds, watched = EXCLUDED.watched, last_played_at = EXCLUDED.last_played_at, updated_at = EXCLUDED.updated_at`,
		f.viewer, file, position, watched, at)
}

func (f splitEpisode) continues(t *testing.T) (row, poster, series string) {
	t.Helper()
	var recent []struct {
		MediaID     string `json:"media_id"`
		MediaFileID string `json:"media_file_id"`
	}
	f.get(t, "/api/playback/recent", &recent)
	for _, item := range recent {
		if item.MediaID == f.media.String() {
			row = item.MediaFileID
		}
	}
	got := f.do(t, http.MethodPost, "/api/playback/summary", `{"media_ids":["`+f.media.String()+`"]}`, f.viewerToken, false)
	var summary []PlaybackSummaryItem
	if err := json.Unmarshal(got.Body.Bytes(), &summary); err != nil {
		t.Fatalf("summary %s: %v", got.Body.String(), err)
	}
	if len(summary) == 1 && summary[0].CurrentFileID != nil {
		poster = *summary[0].CurrentFileID
	}
	var resume seriesResumeResponse
	f.get(t, "/api/playback/series/"+f.media.String()+"/resume", &resume)
	if resume.MediaFileID != nil {
		series = *resume.MediaFileID
	}
	return row, poster, series
}

func TestContinueWatchingGoesOnWithTheSecondHalf(t *testing.T) {
	f := seedSplitEpisode(t)
	for _, step := range []struct {
		name     string
		file     uuid.UUID
		watched  bool
		position float64
		ago      time.Duration
		want     uuid.UUID
	}{
		{"a half-watched first half", f.first, false, 900, 4 * time.Hour, f.first},
		{"a finished first half", f.first, true, 0, 3 * time.Hour, f.second},
		{"a half-watched second half", f.second, false, 900, 2 * time.Hour, f.second},
		{"a finished second half", f.second, true, 0, time.Hour, f.following},
	} {
		f.watch(t, step.file, step.watched, step.position, step.ago)
		if row, poster, series := f.continues(t); row != step.want.String() || poster != step.want.String() || series != step.want.String() {
			t.Errorf("%s: the home row continues with %s, the poster with %s and the series with %s, want %s", step.name, row, poster, series, step.want)
		}
	}
}

func TestASplitEpisodeIsWatchedOnlyWhenAllItsPartsAre(t *testing.T) {
	f := seedSplitEpisode(t)
	watched := func() bool {
		t.Helper()
		var states []PlaybackStateResponse
		f.get(t, "/api/playback/media/"+f.media.String(), &states)
		for _, state := range states {
			if state.MediaFileID == f.first.String() {
				return state.Watched
			}
		}
		return false
	}
	f.watch(t, f.first, true, 0, time.Hour)
	if watched() {
		t.Error("the episode counts as watched after its first half")
	}
	f.watch(t, f.second, true, 0, time.Minute)
	if !watched() {
		t.Error("the episode does not count as watched after both halves")
	}
	var episode string
	if err := f.db.QueryRow(`SELECT id FROM tv_episodes WHERE media_file_id = $1`, f.first).Scan(&episode); err != nil {
		t.Fatal(err)
	}
	for scope, files := range map[string]int{``: 3, `"season_number":1,`: 3, `"season_number":2,`: 0, `"episode_id":"` + episode + `",`: 2} {
		mark := func(watched string) string {
			t.Helper()
			return f.do(t, http.MethodPost, "/api/playback/watched", `{"media_id":"`+f.media.String()+`",`+scope+`"watched":`+watched+`}`, f.viewerToken, false).Body.String()
		}
		f.exec(`DELETE FROM playback_state WHERE user_id = $1`, f.viewer)
		answer := mark("true")
		count := func() (n int) {
			t.Helper()
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM playback_state WHERE user_id = $1 AND watched = TRUE`, f.viewer).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if got := count(); got != files {
			t.Errorf("marking {%s} left %d files watched, want %d: %s", scope, got, files, answer)
		}
		answer = mark("false")
		if got := count(); got != 0 {
			t.Errorf("resetting {%s} left %d files watched: %s", scope, got, answer)
		}
	}
}

func TestAWaitingJobCanBeCancelled(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.jobs = scanner.New(scanner.Deps{
		DB: f.db, LogDebug: func(string, ...any) {}, BroadcastJobByID: func(uuid.UUID) {}, NotifySchedules: func() {},
	})
	library, job := f.seedLibrary(t, true), uuid.New()
	f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status) VALUES ($1, $2, 'scan', 'pending')`, job, library)
	path := "/api/libraries/" + library.String() + "/jobs/" + job.String()
	if got := f.do(t, http.MethodDelete, path, "", f.adminToken, false); got.Code != http.StatusAccepted || !strings.Contains(got.Body.String(), `"cancelled"`) {
		t.Fatalf("cancelling a waiting job answered %d: %s", got.Code, got.Body.String())
	}
	var status string
	if err := f.db.QueryRow(`SELECT status FROM library_jobs WHERE id = $1`, job).Scan(&status); err != nil || status != "cancelled" {
		t.Errorf("the job is %q, %v", status, err)
	}
	if got := f.do(t, http.MethodDelete, path, "", f.adminToken, false); got.Code != http.StatusNotFound {
		t.Errorf("a job that already ended answered %d", got.Code)
	}
}

func TestALibraryFolderHasToExistWhenItIsAdded(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	if err := os.Mkdir(filepath.Join(root, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	create := func(path string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"name": "Films", "library_type": "movie", "paths": []string{path}})
		got := f.do(t, http.MethodPost, "/api/libraries", string(body), f.adminToken, false)
		return got.Code, got.Body.String()
	}
	for _, path := range []string{"flims", "note.txt"} {
		if code, body := create(path); code != http.StatusBadRequest || !strings.Contains(body, path) {
			t.Errorf("adding %q answered %d: %s", path, code, body)
		}
	}
	code, body := create("films")
	if code != http.StatusCreated {
		t.Fatalf("adding a folder that exists answered %d: %s", code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "films")); err != nil {
		t.Fatal(err)
	}
	patch := `{"name":"Films at home","library_type":"movie","paths":["films"]}`
	if got := f.do(t, http.MethodPatch, "/api/libraries/"+created.ID, patch, f.adminToken, false); got.Code != http.StatusOK {
		t.Errorf("a library whose storage is offline could not be renamed: %d %s", got.Code, got.Body.String())
	}
}
