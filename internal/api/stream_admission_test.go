// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stream limits cover starts before the first playback report and renewed media requests

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func streamAdmissionFixture(t *testing.T, limit, titles int) (*playbackFixture, *gin.Engine, []uuid.UUID) {
	t.Helper()
	f := newPlaybackFixture(t, "audiobook")
	f.server.config = &config.Config{MediaPath: t.TempDir(), JWTSecret: "admission-test-secret"}
	f.server.background = context.Background()
	f.server.streamAuth = map[string]streamAuthEntry{}
	settings := f.server.currentServerSettings()
	settings.MaxConcurrentStreams = limit
	f.server.serverSettings.set(settings)
	ids := []uuid.UUID{f.fileID}
	for i := 1; i < titles; i++ {
		mediaID, fileID := uuid.New(), uuid.New()
		f.exec(`INSERT INTO media (id, library_id, title, media_type) SELECT $1, library_id, 'Other title', media_type FROM media WHERE id = $2`, mediaID, f.mediaID)
		f.exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, 3600)`, fileID, mediaID, fmt.Sprintf("%d.m4b", i))
		ids = append(ids, fileID)
	}
	for _, id := range ids {
		path, err := f.server.getMediaFilePath(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture audio"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	session := liveAuthSession(t, f.db, f.userID)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user_id", f.userID.String()); c.Set("session_id", session); c.Next() })
	router.POST("/session", f.server.createStreamSession)
	router.GET("/play", f.server.playStream)
	return f, router, ids
}

func startTestStream(router *gin.Engine, fileID uuid.UUID) *httptest.ResponseRecorder {
	body, _ := json.Marshal(streamSessionRequest{MediaFileID: fileID.String(), Quality: "original"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(body)))
	return response
}

func TestConcurrentStreamStartsReserveCapacityBeforeReports(t *testing.T) {
	_, router, ids := streamAdmissionFixture(t, 2, 16)
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, len(ids))
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { ; <-start; responses <- startTestStream(router, id) })
	}
	close(start)
	wg.Wait()
	close(responses)
	accepted := 0
	for response := range responses {
		switch response.Code {
		case http.StatusOK:
			accepted++
		case http.StatusTooManyRequests:
			var body struct {
				Code  string `json:"code"`
				Limit int    `json:"limit"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Code != ErrStreamLimitReached || body.Limit != 2 {
				t.Errorf("the refusal carries %s, want the stream limit code and the limit", response.Body.String())
			}
		default:
			t.Errorf("unexpected status %d: %s", response.Code, response.Body.String())
		}
	}
	if accepted != 2 {
		t.Errorf("accepted %d concurrent titles with limit 2", accepted)
	}
}

func TestStreamReservationsKeepSameTitleHandoffs(t *testing.T) {
	f, _, ids := streamAdmissionFixture(t, 1, 2)
	sibling := f.siblingFile(t)
	first, err := f.server.reserveStream(context.Background(), f.userID, ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	first(true)
	for _, id := range []uuid.UUID{ids[0], sibling} {
		finish, err := f.server.reserveStream(context.Background(), f.userID, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		finish(false)
	}
	if finish, err := f.server.reserveStream(context.Background(), f.userID, ids[1], 1); !errors.Is(err, errStreamLimit) {
		if finish != nil {
			finish(false)
		}
		t.Fatalf("failed same-title request erased the successful reservation: %v", err)
	}
}

func TestStreamReservationHeldRequestsAndExpiry(t *testing.T) {
	f, _, ids := streamAdmissionFixture(t, 1, 2)
	first, err := f.server.reserveStream(context.Background(), f.userID, ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	f.server.streamAdmissions.users[f.userID].files[ids[0]].until = time.Now().Add(-time.Hour)
	if finish, err := f.server.reserveStream(context.Background(), f.userID, ids[1], 1); !errors.Is(err, errStreamLimit) {
		if finish != nil {
			finish(false)
		}
		t.Fatalf("active transfer lost capacity: %v", err)
	}
	first(false)
	second, err := f.server.reserveStream(context.Background(), f.userID, ids[1], 1)
	if err != nil {
		t.Fatal(err)
	}
	second(true)
	f.server.streamAdmissions.users[f.userID].files[ids[1]].until = time.Now().Add(-time.Hour)
	retry, err := f.server.reserveStream(context.Background(), f.userID, ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	retry(false)
	if len(f.server.streamAdmissions.users[f.userID].files) != 0 {
		t.Fatal("expired and failed reservations were retained")
	}
}

func TestStreamAdmissionHonorsPlaybackAndPauseLimits(t *testing.T) {
	for _, pausedAgo := range []time.Duration{0, 2 * time.Minute} {
		t.Run(pausedAgo.String(), func(t *testing.T) {
			f, router, ids := streamAdmissionFixture(t, 1, 2)
			f.seedPaused(t, 100, pausedAgo)
			response := startTestStream(router, ids[1])
			want := http.StatusTooManyRequests
			if pausedAgo > time.Minute {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Fatalf("status %d, want %d: %s", response.Code, want, response.Body.String())
			}
		})
	}
}

func TestFailedStreamStartReleasesReservation(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	path, err := f.server.getMediaFilePath(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if response := startTestStream(router, ids[0]); response.Code != http.StatusNotFound {
		t.Fatalf("missing file returned %d", response.Code)
	}
	if response := startTestStream(router, ids[1]); response.Code != http.StatusOK {
		t.Fatalf("failed start held capacity: %d %s", response.Code, response.Body.String())
	}
}

func TestExistingStreamTokenMustReacquireCapacity(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	token, err := f.server.signStreamToken(streamTokenClaims{UserID: f.userID.String(), FileID: ids[0].String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if response := startTestStream(router, ids[1]); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/play?token="+token, nil))
		return response
	}
	if response := request(); response.Code != http.StatusTooManyRequests {
		t.Fatalf("old token bypassed capacity: %d", response.Code)
	}
	f.server.streamAdmissions.users[f.userID].files[ids[1]].until = time.Now().Add(-time.Hour)
	if response := request(); response.Code != http.StatusOK {
		t.Fatalf("old token could not resume after expiry: %d %s", response.Code, response.Body.String())
	}
}

func TestStreamAdmissionFailsClosedOnUnavailablePlaybackState(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 1)
	f.exec(`ALTER TABLE playback_state RENAME TO unavailable_playback_state`)
	t.Cleanup(func() { f.exec(`ALTER TABLE unavailable_playback_state RENAME TO playback_state`) })
	response := startTestStream(router, ids[0])
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
		t.Fatalf("unavailable capacity allowed a start: %d %s", response.Code, response.Body.String())
	}
	if len(f.server.streamAdmissions.users[f.userID].files) != 0 {
		t.Fatal("failed lookup reserved capacity")
	}
}

func TestBlockedAdmissionDoesNotBlockAnotherAccountTransfer(t *testing.T) {
	f, _, ids := streamAdmissionFixture(t, 1, 2)
	otherUser := uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`, otherUser, otherUser.String(), otherUser.String()+"@example.test")
	existing, err := f.server.reserveStream(context.Background(), otherUser, ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	existing(true)
	f.db.SetMaxOpenConns(1)
	held, err := f.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blocked := make(chan error, 1)
	before := f.db.Stats().WaitCount
	go func() {
		finish, err := f.server.reserveStream(ctx, f.userID, ids[1], 1)
		if finish != nil {
			finish(false)
		}
		blocked <- err
	}()
	deadline := time.Now().Add(time.Second)
	for f.db.Stats().WaitCount == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if f.db.Stats().WaitCount == before {
		t.Fatal("admission never waited on the database")
	}
	resumed := make(chan error, 1)
	go func() {
		finish, err := f.server.reserveStream(context.Background(), otherUser, ids[0], 1)
		if finish != nil {
			finish(true)
		}
		resumed <- err
	}()
	select {
	case err := <-resumed:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("another account's cached transfer waited on a blocked admission")
		cancel()
		if err := <-resumed; err != nil {
			t.Error(err)
		}
	}
	cancel()
	if err := <-blocked; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled admission: %v", err)
	}
}

func TestStreamAdmissionCountsOtherTitleOnceAcrossFiles(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 2, 2)
	f.seedPaused(t, 100, 0)
	sibling := f.siblingFile(t)
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, updated_at) VALUES ($1, $2, NOW())`, f.userID, sibling)
	response := startTestStream(router, ids[1])
	if response.Code != http.StatusOK {
		t.Fatalf("same-title files consumed multiple slots: %d %s", response.Code, response.Body.String())
	}
}

func TestExistingHLSTokenMustReacquireCapacity(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	s := f.server
	s.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: filepath.Join(t.TempDir(), "missing-ffmpeg"), FFprobePath: filepath.Join(t.TempDir(), "missing-probe")})
	t.Cleanup(func() { s.transcoder.Shutdown(context.Background()) })
	sess, err := s.transcoder.CreateSession(context.Background(), transcode.SessionOptions{
		FileID: ids[0].String(), UserID: f.userID.String(), InputPath: "fixture.mkv",
		Info: &transcode.MediaInfo{Duration: 10, Streams: []transcode.Stream{{CodecType: "video", CodecName: "h264", Width: 640, Height: 360}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.signStreamToken(streamTokenClaims{UserID: f.userID.String(), FileID: ids[0].String(), SessionID: sess.ID, AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	router.GET("/hls/:sessionId/*resource", s.serveStreamResource)
	if response := startTestStream(router, ids[1]); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/hls/"+sess.ID+"/master.m3u8?token="+token, nil))
		return response
	}
	if response := request(); response.Code != http.StatusTooManyRequests {
		t.Fatalf("HLS token bypassed capacity: %d", response.Code)
	}
	s.streamAdmissions.users[f.userID].files[ids[1]].until = time.Now().Add(-time.Hour)
	if response := request(); response.Code != http.StatusOK {
		t.Fatalf("HLS could not resume after expiry: %d %s", response.Code, response.Body.String())
	}
}

func TestPlaybackReportCannotGrantAnAdditionalStream(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	if response := startTestStream(router, ids[1]); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	f.seedPaused(t, 100, 0)
	if response := startTestStream(router, ids[0]); response.Code != http.StatusTooManyRequests {
		t.Fatalf("an unreserved report granted a second title: %d", response.Code)
	}
}

func TestBufferedPlaybackHeartbeatRenewsOnlyAnExistingReservation(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	if response := startTestStream(router, ids[0]); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	account := f.server.streamAdmissions.users[f.userID]
	account.mu.Lock()
	account.files[ids[0]].until = time.Now().Add(time.Second)
	account.mu.Unlock()
	account.used = time.Now().Add(-streamStartGrace)
	if status := f.report(t, false, 120); status != "updated" {
		t.Fatalf("heartbeat status = %s", status)
	}
	account.mu.Lock()
	remaining := time.Until(account.files[ids[0]].until)
	account.mu.Unlock()
	if remaining < 20*time.Second || time.Since(account.used) > time.Second {
		t.Fatal("heartbeat did not renew buffered playback")
	}
	if response := startTestStream(router, ids[1]); response.Code != http.StatusTooManyRequests {
		t.Fatalf("buffered stream lost reservation: %d", response.Code)
	}
	account.mu.Lock()
	until := account.files[ids[0]].until
	account.mu.Unlock()
	if status := f.report(t, true, 120); status != "updated" {
		t.Fatal(status)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.files[ids[0]].until != until {
		t.Fatal("paused heartbeats extended capacity indefinitely")
	}
}

func TestMissingFileAdmissionReturnsNotFound(t *testing.T) {
	f, _, ids := streamAdmissionFixture(t, 1, 1)
	f.exec(`DELETE FROM media_files WHERE id=$1`, ids[0])
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodGet, "/play", nil)
	if finish := f.server.beginStreamRequest(c, f.userID.String(), ids[0].String()); finish != nil {
		finish()
		t.Fatal("deleted file admitted")
	}
	if response.Code != http.StatusNotFound || response.Header().Get("Retry-After") != "" {
		t.Fatalf("deleted file became retryable: %d %v", response.Code, response.Header())
	}
}
