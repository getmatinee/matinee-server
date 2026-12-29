// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the admin stop, its ended row, the expired verdict and the grace period that holds off a retrying player

package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"

	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func TestAdminStopEndsTheRowAndExpiresTheNextReport(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.transcoder = &transcode.Manager{}
	libraryID := uuid.New()
	mediaID := uuid.New()
	fileID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'stop-scratch', 'movie')`, libraryID)
	f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, f.viewer)
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Stop Me', 'movie')`, mediaID, libraryID)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, 'video/stop.mkv', 6000)`, fileID, mediaID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })

	report := fmt.Sprintf(`{"media_file_id":"%s","current_time_seconds":900,"paused":false}`, fileID)
	if rec := f.do(t, http.MethodPut, "/api/playback/state", report, f.viewerToken, false); rec.Code != http.StatusOK {
		t.Fatalf("first report answered %d: %s", rec.Code, rec.Body.String())
	}

	stop := fmt.Sprintf(`{"user_id":"%s","media_file_id":"%s"}`, f.viewer, fileID)
	if code := f.do(t, http.MethodPost, "/api/admin/activity/stop", stop, f.viewerToken, false).Code; code != http.StatusForbidden {
		t.Errorf("a plain user stopped a playback with %d", code)
	}
	if rec := f.do(t, http.MethodPost, "/api/admin/activity/stop", stop, f.adminToken, false); rec.Code != http.StatusOK {
		t.Fatalf("stop answered %d: %s", rec.Code, rec.Body.String())
	}
	var stopped bool
	_ = f.db.QueryRow(`SELECT stopped_at IS NOT NULL FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.viewer, fileID).Scan(&stopped)
	if !stopped {
		t.Error("the playback row is not ended")
	}

	rec := f.do(t, http.MethodPut, "/api/playback/state", report, f.viewerToken, false)
	var verdict struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &verdict)
	if verdict.Status != "expired" || verdict.Reason != "stopped" {
		t.Errorf("the report after the stop answered %s, want expired with reason stopped", rec.Body.String())
	}
	for _, paused := range []bool{true, false} {
		body := fmt.Sprintf(`{"media_file_id":"%s","current_time_seconds":900,"paused":%t}`, fileID, paused)
		result := f.do(t, http.MethodPut, "/api/playback/state", body, f.viewerToken, false)
		if err := json.Unmarshal(result.Body.Bytes(), &verdict); err != nil {
			t.Fatal(err)
		}
		if verdict.Status != "expired" || verdict.Reason != "stopped" {
			t.Errorf("paused=%t: %s", paused, result.Body.String())
		}
	}
	result := f.do(t, http.MethodPost, "/api/stream/sessions", fmt.Sprintf(`{"media_file_id":"%s","quality":"original"}`, fileID), f.viewerToken, false)
	var failure struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if result.Code != http.StatusForbidden || failure.Code != "player.stoppedByAdmin" || failure.Error == "playback_stopped" {
		t.Errorf("stopped session lacks a translatable error: %d %s", result.Code, result.Body.String())
	}

}

func TestStopGraceHoldsOffARetryingPlayer(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	s := f.server
	ctx := context.Background()
	if err := s.stopPlayback(ctx, f.userID, f.fileID); err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.resumePlayback(ctx, f.userID.String(), f.fileID.String()); err != nil || allowed {
		t.Fatalf("immediate resume = %t, %v", allowed, err)
	}
	at := time.Now().Add(-2 * stoppedPlaybackGrace).Unix()
	f.exec(`UPDATE playback_stops SET stopped_at = $1`, at)
	s.stoppedPlayback = nil
	if allowed, err := s.resumePlayback(ctx, f.userID.String(), f.fileID.String()); err != nil || !allowed {
		t.Fatalf("resume after grace = %t, %v", allowed, err)
	}
	s.stoppedPlayback = nil
	stop, err := s.playbackStop(ctx, f.userID.String(), f.fileID.String())
	if err != nil || !stop.resumed || stop.at != at {
		t.Fatalf("resume lost the durable cutoff: %+v, %v", stop, err)
	}
	if allowed, err := s.resumePlayback(ctx, uuid.NewString(), f.fileID.String()); err != nil || !allowed {
		t.Fatalf("unrelated resume = %t, %v", allowed, err)
	}
}

func TestNewPlaybackDoesNotReviveStoppedTokensAcrossRestart(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	s := f.server
	router.GET("/hls/:sessionId/*resource", s.serveStreamResource)
	router.GET("/subtitle", s.serveDirectSubtitle)
	router.GET("/trickplay/:fileId/:resource", s.serveTrickplay)
	at := time.Now().Add(-2 * stoppedPlaybackGrace)
	f.exec(`INSERT INTO playback_stops (user_id, media_file_id, stopped_at) VALUES ($1, $2, $3)`, f.userID, ids[0], at.Unix())
	oldTokens := make(map[string]string)
	for _, sessionID := range []string{"", "stopped-session"} {
		token, err := s.signStreamToken(streamTokenClaims{UserID: f.userID.String(), FileID: ids[0].String(), SessionID: sessionID, AuthSessionID: liveAuthSession(t, f.db, f.userID)}, at.Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		oldTokens[sessionID] = token
	}
	started := startTestStream(router, ids[0])
	if started.Code != http.StatusOK {
		t.Fatalf("new playback: %d %s", started.Code, started.Body.String())
	}
	var session streamSessionResponse
	if err := json.Unmarshal(started.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(session.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			s = &Server{db: f.db, config: s.config, streamAuth: map[string]streamAuthEntry{}}
			router = gin.New()
			router.GET("/play", s.playStream)
			router.GET("/hls/:sessionId/*resource", s.serveStreamResource)
			router.GET("/subtitle", s.serveDirectSubtitle)
			router.GET("/trickplay/:fileId/:resource", s.serveTrickplay)
		}
		for _, path := range []string{
			"/play?token=" + oldTokens[""],
			"/hls/stopped-session/master.m3u8?token=" + oldTokens["stopped-session"],
			"/subtitle?idx=0&token=" + oldTokens[""],
			"/trickplay/" + ids[0].String() + "/manifest?token=" + oldTokens[""],
		} {
			result := httptest.NewRecorder()
			router.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
			if result.Code != http.StatusForbidden || !strings.Contains(result.Body.String(), `"code":"player.stoppedByAdmin"`) {
				t.Fatalf("restart=%t old token at %s: %d %s", restart, strings.Split(path, "?")[0], result.Code, result.Body.String())
			}
		}
		result := httptest.NewRecorder()
		router.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/play?"+parsed.RawQuery, nil))
		if result.Code != http.StatusOK || result.Body.String() != "fixture audio" {
			t.Errorf("restart=%t new token: %d %s", restart, result.Code, result.Body.String())
		}
	}
}

func TestStopCutoffIncludesTokensSignedAfterStopForAnEarlierStart(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	startedAt := time.Now().Add(-time.Minute)
	if err := f.server.stopPlayback(context.Background(), f.userID, ids[0]); err != nil {
		t.Fatal(err)
	}
	token, err := f.server.signStreamToken(streamTokenClaims{UserID: f.userID.String(), FileID: ids[0].String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, startedAt)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := f.server.parseStreamToken(token)
	if err != nil || claims.IssuedAt.Unix() != startedAt.Unix() || claims.ExpiresAt.Unix() != startedAt.Add(streamTokenLifetime).Unix() {
		t.Fatalf("token lifetime does not belong to its start request: %+v, %v", claims, err)
	}
	result := httptest.NewRecorder()
	router.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/play?token="+token, nil))
	if result.Code != http.StatusForbidden || !strings.Contains(result.Body.String(), "player.stoppedByAdmin") {
		t.Fatalf("a delayed start survived the stop: %d %s", result.Code, result.Body.String())
	}
}

func TestPlaybackStopLoadFailureRefusesPlaybackAndCanRetry(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	f.exec(`ALTER TABLE playback_stops RENAME TO playback_stops_hidden`)
	result := startTestStream(router, ids[0])
	if result.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing stop registry admitted playback: %d %s", result.Code, result.Body.String())
	}
	f.exec(`ALTER TABLE playback_stops_hidden RENAME TO playback_stops`)
	if result := startTestStream(router, ids[0]); result.Code != http.StatusOK {
		t.Fatalf("load failure poisoned the cache: %d %s", result.Code, result.Body.String())
	}
}

func TestFailedAdministrativeStopDoesNotPartiallyEndPlayback(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds) VALUES ($1, $2, 120)`, f.userID, f.fileID)
	if _, err := f.server.playbackStop(context.Background(), f.userID.String(), f.fileID.String()); err != nil {
		t.Fatal(err)
	}
	f.exec(`DROP TABLE playback_stops`)
	if err := f.server.stopPlayback(context.Background(), f.userID, f.fileID); err == nil {
		t.Fatal("stop succeeded without persisting its cutoff")
	}
	var stopped bool
	if err := f.db.QueryRow(`SELECT stopped_at IS NOT NULL FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.userID, f.fileID).Scan(&stopped); err != nil {
		t.Fatal(err)
	}
	if stopped || len(f.server.stoppedPlayback) != 0 {
		t.Fatal("failed transaction ended playback or published a stop")
	}
}

func TestAdminStopReasonTakesPrecedenceForPausedKeepAlive(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	f.seedPaused(t, 120, time.Second)
	if err := f.server.stopPlayback(context.Background(), f.userID, f.fileID); err != nil {
		t.Fatal(err)
	}
	req := PlaybackStateRequest{MediaFileID: f.fileID.String(), CurrentTimeSeconds: 120, Paused: true}
	if !f.server.isEndedSessionKeepAlive(f.userID, f.fileID, req) {
		t.Fatal("fixture is not an ended-session keep-alive")
	}
	response := f.post(t, f.server.updatePlaybackState, req, false)
	var verdict struct{ Status, Reason string }
	if err := json.Unmarshal(response.Body.Bytes(), &verdict); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || verdict.Status != "expired" || verdict.Reason != "stopped" {
		t.Fatalf("paused stop lost its reason: %d %s", response.Code, response.Body.String())
	}
}

// Every segment, playlist and direct-play request takes the lock the stop check needs
func TestStopCheckDoesNotWaitForTheStopTransaction(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	if _, err := f.server.playbackStop(context.Background(), f.userID.String(), f.fileID.String()); err != nil {
		t.Fatal(err)
	}
	// One connection, held by this transaction, is what keeps the stop parked in the database layer
	f.db.SetMaxOpenConns(1)
	hog, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hog.Rollback() }()

	stopped := make(chan error, 1)
	go func() { stopped <- f.server.stopPlayback(context.Background(), f.userID, f.fileID) }()
	time.Sleep(50 * time.Millisecond)

	checked := make(chan error, 1)
	go func() {
		_, err := f.server.playbackStop(context.Background(), f.userID.String(), f.fileID.String())
		checked <- err
	}()
	// Stopping the timer leaves nothing pending to race the timezone the next server applies
	patience := time.NewTimer(time.Second)
	defer patience.Stop()
	select {
	case err := <-checked:
		if err != nil {
			t.Fatalf("the token check failed: %v", err)
		}
	case <-patience.C:
		t.Fatal("a token check waited for the administrative stop's database work")
	}
	if err := hog.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("the stop failed once the database was free: %v", err)
	}
	stop, err := f.server.playbackStop(context.Background(), f.userID.String(), f.fileID.String())
	if err != nil || !stop.active() {
		t.Fatalf("the cache lost the recorded cutoff: %+v, %v", stop, err)
	}
}

// Stops written while a resume runs are a newer cutoff and must survive in the database and the cache
func TestResumeLeavesANewerStopInPlace(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	media := f.seedMedia(t, library, "movie")
	fileID := f.seedFile(t, media, 1)
	older := time.Now().Add(-2 * time.Hour).Unix()
	newer := time.Now().Add(-time.Hour).Unix()
	f.exec(`INSERT INTO playback_stops (user_id, media_file_id, stopped_at, resumed) VALUES ($1, $2, $3, FALSE)`, f.viewer, fileID, newer)

	// The cache carries what an earlier read saw, the row already carries the newer stop
	f.server.stoppedPlaybackMu.Lock()
	f.server.stoppedPlayback = map[string]playbackStop{
		stoppedPlaybackKey(f.viewer.String(), fileID.String()): {at: older},
	}
	f.server.stoppedPlaybackMu.Unlock()

	if _, err := f.server.resumePlayback(context.Background(), f.viewer.String(), fileID.String()); err != nil {
		t.Fatal(err)
	}
	var resumed bool
	if err := f.db.QueryRow(`SELECT resumed FROM playback_stops WHERE user_id = $1 AND media_file_id = $2`, f.viewer, fileID).Scan(&resumed); err != nil {
		t.Fatal(err)
	}
	if resumed {
		t.Error("resuming an older stop marked the newer one resumed, so it is lost after a restart")
	}
}
