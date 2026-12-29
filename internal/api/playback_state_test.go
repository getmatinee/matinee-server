// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the playback progress rules that decide when a session is alive

package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	testPauseLimitMinutes = 1
	testFileDuration      = 3600
	testDeviceID          = "test-device"
)

type playbackFixture struct {
	server  *Server
	db      *sql.DB
	userID  uuid.UUID
	mediaID uuid.UUID
	fileID  uuid.UUID
	exec    func(query string, args ...any)
}

type storedState struct {
	position    float64
	paused      bool
	pausedSince sql.NullTime
	stoppedAt   sql.NullTime
}

func testPlaybackSettings() models.ServerSettings {
	return models.ServerSettings{
		MinResumeSeconds:        60,
		WatchedThresholdPercent: 90,
		MaxPauseMinutesVideo:    testPauseLimitMinutes,
		MaxPauseMinutesAudio:    testPauseLimitMinutes,
	}
}

func newPlaybackFixture(t *testing.T, mediaType string) *playbackFixture {
	t.Helper()
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)

	server := &Server{db: db}
	server.serverSettings.set(testPlaybackSettings())

	userID, libraryID, mediaID, fileID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		userID, "pb-"+userID.String(), userID.String()+"@example.test")
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'scratch', 'audiobooks')`, libraryID)
	exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, userID)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Scratch Title', $3)`,
		mediaID, libraryID, mediaType)
	exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, $4)`,
		fileID, mediaID, "audiobooks/scratch/01.m4b", testFileDuration)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM play_events WHERE user_id = $1`, userID)
		_, _ = db.Exec(`DELETE FROM playback_state WHERE user_id = $1`, userID)
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
		_, _ = db.Exec(`DELETE FROM users WHERE id = $1`, userID)
	})

	return &playbackFixture{server: server, db: db, userID: userID, mediaID: mediaID, fileID: fileID, exec: exec}
}

// Adds the sibling file the single-file watched scope must leave alone
func (f *playbackFixture) siblingFile(t *testing.T) uuid.UUID {
	t.Helper()
	fileID := uuid.New()
	f.exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, $4)`,
		fileID, f.mediaID, "audiobooks/scratch/02.m4b", testFileDuration)
	return fileID
}

// Returns a file in a library the user was never granted, which a well-behaved client never reports against
func (f *playbackFixture) ungrantedFile(t *testing.T, mediaType string) uuid.UUID {
	t.Helper()
	libraryID, mediaID, fileID := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'foreign', 'audiobooks')`, libraryID)
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Foreign Title', $3)`,
		mediaID, libraryID, mediaType)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, $4)`,
		fileID, mediaID, "audiobooks/foreign/01.m4b", testFileDuration)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM play_events WHERE media_file_id = $1`, fileID)
		_, _ = f.db.Exec(`DELETE FROM playback_state WHERE media_file_id = $1`, fileID)
		_, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	return fileID
}

func (f *playbackFixture) rowCount(t *testing.T, fileID uuid.UUID) int {
	t.Helper()
	var count int
	if err := f.db.QueryRow(`
		SELECT COUNT(*) FROM playback_state WHERE user_id = $1 AND media_file_id = $2
	`, f.userID, fileID).Scan(&count); err != nil {
		t.Fatalf("count state rows: %v", err)
	}
	return count
}

// Seeds a live paused session with the pause clock started pausedAgo back and a fresh heartbeat
func (f *playbackFixture) seedPaused(t *testing.T, position float64, pausedAgo time.Duration) {
	t.Helper()
	if _, err := f.db.Exec(`
		INSERT INTO playback_state (user_id, media_file_id, device_id, current_time_seconds, watched,
			paused, paused_since, stopped_at, last_played_at, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, TRUE, $5, NULL, NOW(), NOW())
	`, f.userID, f.fileID, testDeviceID, position, time.Now().UTC().Add(-pausedAgo)); err != nil {
		t.Fatalf("seed paused row: %v", err)
	}
}

// Derived from the interval text the queries interpolate, so the two cannot drift apart
func activeStreamsWindowDuration(t *testing.T) time.Duration {
	t.Helper()
	var seconds int
	if _, err := fmt.Sscanf(activeStreamsWindow, "%d seconds", &seconds); err != nil {
		t.Fatalf("parse activeStreamsWindow %q: %v", activeStreamsWindow, err)
	}
	return time.Duration(seconds) * time.Second
}

func (f *playbackFixture) seedStopped(t *testing.T, position float64, stoppedAgo time.Duration) {
	t.Helper()
	stoppedAt := time.Now().UTC().Add(-stoppedAgo)
	if _, err := f.db.Exec(`
		INSERT INTO playback_state (user_id, media_file_id, device_id, current_time_seconds, watched,
			paused, paused_since, stopped_at, last_played_at, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, FALSE, NULL, $5, $5, $6)
	`, f.userID, f.fileID, testDeviceID, position, stoppedAt,
		stoppedAt.Add(-activeStreamsWindowDuration(t))); err != nil {
		t.Fatalf("seed stopped row: %v", err)
	}
}

// Moves every timestamp of the row back, so tests let time pass between keep-alives without sleeping
func (f *playbackFixture) advance(t *testing.T, d time.Duration) {
	t.Helper()
	var updatedAt time.Time
	var stoppedAt, pausedSince sql.NullTime
	if err := f.db.QueryRow(`
		SELECT updated_at, stopped_at, paused_since
		FROM playback_state WHERE user_id = $1 AND media_file_id = $2
	`, f.userID, f.fileID).Scan(&updatedAt, &stoppedAt, &pausedSince); err != nil {
		t.Fatalf("advance clock: %v", err)
	}
	back := func(v sql.NullTime) any {
		if !v.Valid {
			return nil
		}
		return v.Time.Add(-d)
	}
	if _, err := f.db.Exec(`
		UPDATE playback_state SET updated_at = $3, stopped_at = $4, paused_since = $5
		WHERE user_id = $1 AND media_file_id = $2
	`, f.userID, f.fileID, updatedAt.Add(-d), back(stoppedAt), back(pausedSince)); err != nil {
		t.Fatalf("advance clock: %v", err)
	}
}

func (f *playbackFixture) state(t *testing.T) storedState {
	t.Helper()
	var row storedState
	if err := f.db.QueryRow(`
		SELECT current_time_seconds, paused, paused_since, stopped_at
		FROM playback_state WHERE user_id = $1 AND media_file_id = $2
	`, f.userID, f.fileID).Scan(&row.position, &row.paused, &row.pausedSince, &row.stoppedAt); err != nil {
		t.Fatalf("read state: %v", err)
	}
	return row
}

// Hands back the raw response, so a test can look at a refusal instead of a status verdict
func (f *playbackFixture) post(t *testing.T, handler gin.HandlerFunc, body any, kids bool) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPut, "/api/playback/state", bytes.NewReader(encoded))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user_id", f.userID.String())
	c.Set("device_id", testDeviceID)
	if kids {
		c.Set("kids_mode_active", true)
	}
	handler(c)
	return recorder
}

// Drives the real handler with one report and returns its status verdict
func (f *playbackFixture) report(t *testing.T, paused bool, position float64) string {
	t.Helper()
	recorder := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{
		MediaFileID:        f.fileID.String(),
		CurrentTimeSeconds: position,
		Paused:             paused,
	}, false)

	if recorder.Code != http.StatusOK {
		t.Fatalf("report answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var answer struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode answer %q: %v", recorder.Body.String(), err)
	}
	return answer.Status
}

// Music draws its own two lines, so its tests need a track length of their own
func (f *playbackFixture) setDuration(t *testing.T, seconds int) {
	t.Helper()
	f.exec(`UPDATE media_files SET duration_seconds = $2 WHERE id = $1`, f.fileID, seconds)
}

func (f *playbackFixture) lastPlayed(t *testing.T) sql.NullTime {
	t.Helper()
	var at sql.NullTime
	if err := f.db.QueryRow(`SELECT last_played_at FROM playback_state WHERE media_file_id = $1`, f.fileID).Scan(&at); err != nil {
		t.Fatalf("read last_played_at: %v", err)
	}
	return at
}

func (f *playbackFixture) watchedFlag(t *testing.T) bool {
	t.Helper()
	var watched bool
	if err := f.db.QueryRow(`SELECT watched FROM playback_state WHERE media_file_id = $1`, f.fileID).Scan(&watched); err != nil {
		t.Fatalf("read watched: %v", err)
	}
	return watched
}

// Listened tracks reach recently played and skipped ones leave no trace, which the 60 s resume minimum would get wrong
func TestMusicCountsAsPlayedAtItsOwnLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		position float64
		durable  bool
	}{
		{name: "a skip leaves the row without a timestamp", position: musicPlayMinimum - 5},
		{name: "half a minute counts as listened to", position: musicPlayMinimum, durable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "music")
			f.setDuration(t, 200)
			f.report(t, false, tc.position)

			if got := f.lastPlayed(t).Valid; got != tc.durable {
				t.Errorf("last_played_at set = %v, want %v", got, tc.durable)
			}
			if got := f.state(t).position; got != tc.position {
				t.Errorf("the playhead is %v, want %v stored either way", got, tc.position)
			}
		})
	}
}

// Replaying a heard track must clear its mark, or the weaker report moves the playhead under a contradicting flag
func TestMusicTickDoesNotOutliveAReplay(t *testing.T) {
	f := newPlaybackFixture(t, "music")
	f.setDuration(t, 200)

	f.report(t, false, 200)
	if !f.watchedFlag(t) {
		t.Fatal("finishing the track did not mark it")
	}

	f.advance(t, time.Minute)
	f.report(t, false, 40)
	if f.watchedFlag(t) {
		t.Error("the tick survived a replay that got nowhere near the end")
	}
}

// Songs restart and long mixes resume, which depends on the track length rather than how far in the listener got
func TestMusicResumesOnlyATrackLongEnoughToBeWorthIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration int
		played   float64
		want     float64
	}{
		{name: "an ordinary song always starts again", duration: 200, played: 100},
		{name: "a mix resumes where it was left", duration: 2017, played: 275, want: 275},
		{name: "a mix barely started does not", duration: 2017, played: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "music")
			f.setDuration(t, tc.duration)
			f.report(t, false, tc.played)

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/state/"+f.fileID.String(), nil)
			c.Params = gin.Params{{Key: "media_file_id", Value: f.fileID.String()}}
			c.Set("user_id", f.userID.String())
			f.server.getPlaybackState(c)
			if recorder.Code != http.StatusOK {
				t.Fatalf("read answered %d: %s", recorder.Code, recorder.Body.String())
			}
			var answer PlaybackStateResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
				t.Fatalf("decode %q: %v", recorder.Body.String(), err)
			}
			if answer.CurrentTimeSeconds != tc.want {
				t.Errorf("resume position is %v, want %v", answer.CurrentTimeSeconds, tc.want)
			}
		})
	}
}

// Never-played files have no timestamp to report, and a struct field cannot be omitted
func TestNeverPlayedFileReportsNoTimestamp(t *testing.T) {
	f := newPlaybackFixture(t, "music")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/state/"+f.fileID.String(), nil)
	c.Params = gin.Params{{Key: "media_file_id", Value: f.fileID.String()}}
	c.Set("user_id", f.userID.String())
	f.server.getPlaybackState(c)

	if body := recorder.Body.String(); strings.Contains(body, "last_played_at") {
		t.Errorf("a file nobody played reports a last played time: %s", body)
	}
}

// Unplayed files must read as absent rather than zero, or a caller cannot tell them from a track at its very start
func TestMusicNeverPlayedReadsAsAbsent(t *testing.T) {
	f := newPlaybackFixture(t, "music")
	f.setDuration(t, 200)

	states, err := f.server.mediaFileStates(f.userID, f.mediaID, "music")
	if err != nil {
		t.Fatalf("read file states: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("got %d file states, want 1", len(states))
	}
	if states[0].currentTime.Valid {
		t.Errorf("a file nobody played reports a position of %v", states[0].currentTime.Float64)
	}
}

// Music has no heard marker on any client, so the toggle has nothing to act on
func TestWatchedToggleRefusesMusic(t *testing.T) {
	f := newPlaybackFixture(t, "music")
	recorder := f.post(t, f.server.setPlaybackWatched, map[string]any{
		"media_id": f.mediaID.String(),
		"watched":  true,
	}, false)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("the toggle answered %d for music, want %d", recorder.Code, http.StatusBadRequest)
	}
}

func TestProgressReportNeedsFileAccess(t *testing.T) {
	const position = 600.0
	cases := []struct {
		name       string
		ungranted  bool
		kids       bool
		wantCode   int
		wantStored bool
	}{
		{"a file the user was granted is written as before", false, false, http.StatusOK, true},
		{"a file in a library the user was never granted is refused", true, false, http.StatusNotFound, false},
		{"kids mode refuses a granted library that is not on the child's list", false, true, http.StatusNotFound, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "audiobook")
			fileID := f.fileID
			if tc.ungranted {
				fileID = f.ungrantedFile(t, "audiobook")
			}

			recorder := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{
				MediaFileID:        fileID.String(),
				CurrentTimeSeconds: position,
			}, tc.kids)

			if recorder.Code != tc.wantCode {
				t.Fatalf("report answered %d, want %d: %s", recorder.Code, tc.wantCode, recorder.Body.String())
			}
			stored := f.rowCount(t, fileID) > 0
			if stored != tc.wantStored {
				t.Errorf("stored row = %v, want %v", stored, tc.wantStored)
			}
		})
	}
}

func TestOfflineBatchAppliesTheRestAroundADeniedEntry(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	foreign := f.ungrantedFile(t, "audiobook")

	type entry struct {
		MediaFileID        string    `json:"media_file_id"`
		CurrentTimeSeconds float64   `json:"current_time_seconds"`
		ClientTimestamp    time.Time `json:"client_timestamp"`
	}
	body := struct {
		Entries []entry `json:"entries"`
	}{Entries: []entry{
		{MediaFileID: foreign.String(), CurrentTimeSeconds: 900, ClientTimestamp: time.Now()},
		{MediaFileID: f.fileID.String(), CurrentTimeSeconds: 600, ClientTimestamp: time.Now()},
	}}

	recorder := f.post(t, f.server.updatePlaybackStateBatch, body, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("batch answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var answer struct {
		Applied int `json:"applied"`
		Skipped int `json:"skipped"`
		Denied  int `json:"denied"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode answer %q: %v", recorder.Body.String(), err)
	}
	if answer.Applied != 1 {
		t.Errorf("applied = %d, want 1", answer.Applied)
	}
	if answer.Denied != 1 {
		t.Errorf("denied = %d, want 1", answer.Denied)
	}
	if answer.Skipped != 0 {
		t.Errorf("skipped = %d, want 0", answer.Skipped)
	}
	if got := f.rowCount(t, f.fileID); got != 1 {
		t.Errorf("the accessible entry stored %d rows, want 1", got)
	}
	if got := f.rowCount(t, foreign); got != 0 {
		t.Errorf("the denied entry stored %d rows, want 0", got)
	}
}

func TestPausedReportAgainstStoppedRow(t *testing.T) {
	const stored = 600.0
	cases := []struct {
		name       string
		stoppedAgo time.Duration
		paused     bool
		position   float64
		wantStatus string
		wantRevive bool
	}{
		{"a keep-alive one tick after the stop is not a resume", 10 * time.Second, true, stored, "expired", false},
		{"a keep-alive an hour after the stop is not a resume either", time.Hour, true, stored, "expired", false},
		{"a report below the position tolerance is still a keep-alive", time.Hour, true, stored + 0.4, "expired", false},
		{"playing again revives the session", time.Hour, false, stored, "updated", true},
		{"a moved playhead revives the session", time.Hour, true, stored + 30, "updated", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "audiobook")
			f.seedStopped(t, stored, tc.stoppedAgo)

			if status := f.report(t, tc.paused, tc.position); status != tc.wantStatus {
				t.Errorf("status = %q, want %q", status, tc.wantStatus)
			}
			row := f.state(t)
			active := f.server.countActiveStreams()
			if tc.wantRevive {
				if row.stoppedAt.Valid {
					t.Error("a genuine resume must clear the stop stamp")
				}
				if active != 1 {
					t.Errorf("revived session counts %d active streams, want 1", active)
				}
				return
			}
			if !row.stoppedAt.Valid {
				t.Error("a keep-alive must not clear the stop stamp")
			}
			if row.position != stored {
				t.Errorf("stored position moved to %v, want %v", row.position, stored)
			}
			if active != 0 {
				t.Errorf("keep-alive put the ended session back among %d active streams", active)
			}
		})
	}
}

func TestPauseClockDoesNotRestartOnStoppedRow(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	f.seedStopped(t, 600, time.Minute)

	// The handler bounces such a report before this statement, so the SQL guard is driven directly
	if _, err := f.db.Exec(playbackUpsert(liveSessionColumns),
		f.userID, f.fileID, testDeviceID, 600.0, false, true, false, true); err != nil {
		t.Fatalf("live upsert: %v", err)
	}

	row := f.state(t)
	if row.pausedSince.Valid {
		t.Error("the pause clock must not start on a row that is already stopped")
	}
	if !row.stoppedAt.Valid {
		t.Error("the stop stamp must survive a report that is not a resume")
	}
}

func TestExpiredPausedSessionStaysRetiredAcrossKeepAlives(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")
	f.seedPaused(t, 600, 2*testPauseLimitMinutes*time.Minute)

	for tick := 1; tick <= 5; tick++ {
		if status := f.report(t, true, 600); status != "expired" {
			t.Fatalf("keep-alive %d answered %q, want %q", tick, status, "expired")
		}
		if active := f.server.countActiveStreams(); active != 0 {
			t.Fatalf("keep-alive %d resurrected the session, %d active streams", tick, active)
		}
		row := f.state(t)
		if !row.stoppedAt.Valid {
			t.Fatalf("keep-alive %d cleared the stop stamp", tick)
		}
		if row.pausedSince.Valid {
			t.Fatalf("keep-alive %d restarted the pause clock", tick)
		}
		f.advance(t, 10*time.Second)
	}
}

// Reports that end the session or change its bookkeeping always land
func TestPlainHeartbeatsBetweenChangesAreNotWritten(t *testing.T) {
	f := newPlaybackFixture(t, "audiobook")

	if status := f.report(t, false, 600); status != "updated" {
		t.Fatalf("first report answered %q, want updated", status)
	}
	if got := f.state(t).position; got != 600 {
		t.Fatalf("first report stored %v, want 600", got)
	}

	// Same session, same shape, only the playhead moved
	if status := f.report(t, false, 700); status != "updated" {
		t.Fatalf("second report answered %q, want updated", status)
	}
	if got := f.state(t).position; got != 600 {
		t.Errorf("a plain heartbeat wrote %v, want the stored 600", got)
	}

	// Pausing changes the session bookkeeping, so it cannot wait
	if status := f.report(t, true, 800); status != "updated" {
		t.Fatalf("paused report answered %q, want updated", status)
	}
	row := f.state(t)
	if row.position != 800 || !row.paused {
		t.Errorf("paused report stored position %v paused %v, want 800 true", row.position, row.paused)
	}
}

// Marking or unmarking one file of an audiobook must never touch its siblings
func TestSetWatchedSingleFileScope(t *testing.T) {
	watched, unwatched := true, false

	t.Run("marking one file leaves the sibling untouched", func(t *testing.T) {
		f := newPlaybackFixture(t, "audiobook")
		sibling := f.siblingFile(t)
		rec := f.post(t, f.server.setPlaybackWatched, setWatchedRequest{
			MediaID: f.mediaID.String(), Watched: &watched, MediaFileID: f.fileID.String(),
		}, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("mark answered %d: %s", rec.Code, rec.Body.String())
		}
		if got := f.rowCount(t, f.fileID); got != 1 {
			t.Errorf("marked file has %d state rows, want 1", got)
		}
		if got := f.rowCount(t, sibling); got != 0 {
			t.Errorf("sibling gained %d state rows, want 0", got)
		}
	})

	t.Run("unmarking one file deletes only its row", func(t *testing.T) {
		f := newPlaybackFixture(t, "audiobook")
		sibling := f.siblingFile(t)
		rec := f.post(t, f.server.setPlaybackWatched, setWatchedRequest{
			MediaID: f.mediaID.String(), Watched: &watched,
		}, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("whole-item mark answered %d: %s", rec.Code, rec.Body.String())
		}
		rec = f.post(t, f.server.setPlaybackWatched, setWatchedRequest{
			MediaID: f.mediaID.String(), Watched: &unwatched, MediaFileID: f.fileID.String(),
		}, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("unmark answered %d: %s", rec.Code, rec.Body.String())
		}
		if got := f.rowCount(t, f.fileID); got != 0 {
			t.Errorf("unmarked file kept %d state rows, want 0", got)
		}
		if got := f.rowCount(t, sibling); got != 1 {
			t.Errorf("sibling has %d state rows after the unmark, want 1", got)
		}
	})

	t.Run("file scope cannot combine with a season", func(t *testing.T) {
		f := newPlaybackFixture(t, "audiobook")
		season := 1
		rec := f.post(t, f.server.setPlaybackWatched, setWatchedRequest{
			MediaID: f.mediaID.String(), Watched: &watched, MediaFileID: f.fileID.String(), SeasonNumber: &season,
		}, false)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("combined scope answered %d, want 400", rec.Code)
		}
	})

	t.Run("a file of another media is refused", func(t *testing.T) {
		f := newPlaybackFixture(t, "audiobook")
		foreign := f.ungrantedFile(t, "audiobook")
		rec := f.post(t, f.server.setPlaybackWatched, setWatchedRequest{
			MediaID: f.mediaID.String(), Watched: &watched, MediaFileID: foreign.String(),
		}, false)
		if rec.Code != http.StatusNotFound {
			t.Errorf("foreign file answered %d, want 404", rec.Code)
		}
		if got := f.rowCount(t, foreign); got != 0 {
			t.Errorf("foreign file gained %d state rows, want 0", got)
		}
	})
}

// The gate itself, so the rules hold without a database behind them
func TestPlaybackWriteGate(t *testing.T) {
	var gate playbackGate
	key := playEventKey{userID: uuid.New(), fileID: uuid.New()}
	base := time.Now()
	mark := playbackMark{at: base, deviceID: "d1", durable: true}

	cases := []struct {
		name     string
		mark     playbackMark
		terminal bool
		want     bool
	}{
		{"the first report of a session", mark, false, true},
		{"a heartbeat that changes nothing", playbackMark{at: base.Add(2 * time.Second), deviceID: "d1", durable: true}, false, false},
		{"a heartbeat that pauses", playbackMark{at: base.Add(3 * time.Second), deviceID: "d1", durable: true, paused: true}, false, true},
		{"a heartbeat past the interval", playbackMark{at: base.Add(3*time.Second + playbackWriteInterval), deviceID: "d1", durable: true, paused: true}, false, true},
		{"the same report from another device", playbackMark{at: base.Add(3*time.Second + playbackWriteInterval), deviceID: "d2", durable: true, paused: true}, false, true},
		{"a report that ends the session", playbackMark{at: base.Add(3*time.Second + playbackWriteInterval), deviceID: "d2", durable: true}, true, true},
		{"the first report after the session ended", playbackMark{at: base.Add(3*time.Second + playbackWriteInterval), deviceID: "d2", durable: true}, false, true},
	}
	for _, tc := range cases {
		if got := gate.writeDue(key, tc.mark, tc.terminal); got != tc.want {
			t.Errorf("%s: writeDue = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeviceRetirementOnlyOnAFileSwitch(t *testing.T) {
	var gate playbackGate
	user, first, second := uuid.New(), uuid.New(), uuid.New()

	if !gate.switchedFile(user, "d1", first) {
		t.Error("the first file on a device did not count as a switch")
	}
	if gate.switchedFile(user, "d1", first) {
		t.Error("the same file on the same device counted as a switch")
	}
	if !gate.switchedFile(user, "d1", second) {
		t.Error("the next file on the device did not count as a switch")
	}
	if gate.switchedFile(user, "", first) {
		t.Error("a report without a device counted as a switch")
	}
}

// Queued reports are history by the time they sync, so every one lands as an ended row off the pause clock
func TestOfflineBatchWritesEndedRows(t *testing.T) {
	for _, extra := range []string{`"paused":true`, `"stopped":true`, `"paused":false`} {
		t.Run(extra, func(t *testing.T) {
			f := newPlaybackFixture(t, "audiobook")
			body := json.RawMessage(`{"entries":[{"media_file_id":"` + f.fileID.String() + `","current_time_seconds":600,` + extra + `}]}`)
			recorder := f.post(t, f.server.updatePlaybackStateBatch, body, false)
			if recorder.Code != http.StatusOK {
				t.Fatalf("batch answered %d: %s", recorder.Code, recorder.Body.String())
			}
			var stopped, paused, live bool
			err := f.db.QueryRow(`
				SELECT stopped_at IS NOT NULL, paused, updated_at > NOW() - INTERVAL '`+activeStreamsWindow+`'
				FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.userID, f.fileID).Scan(&stopped, &paused, &live)
			if err != nil {
				t.Fatal(err)
			}
			if !stopped || paused || live {
				t.Errorf("stopped=%v paused=%v live=%v, want an ended row", stopped, paused, live)
			}
		})
	}
}
