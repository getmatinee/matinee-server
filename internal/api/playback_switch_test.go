// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Playback switching and automatic renewal preserve the lifetime of each listening session

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func playbackSessionForTest(t *testing.T, router *gin.Engine, file uuid.UUID, previous string, status int) streamSessionResponse {
	t.Helper()
	body, err := json.Marshal(streamSessionRequest{MediaFileID: file.String(), Quality: "original", PreviousAttemptID: previous})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(body)))
	if response.Code != status {
		t.Fatalf("session status %d, want %d: %s", response.Code, status, response.Body.String())
	}
	var session streamSessionResponse
	if status == http.StatusOK {
		if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
			t.Fatal(err)
		}
		if session.AttemptID == "" {
			t.Fatal("session lacks an attempt")
		}
	}
	return session
}

func TestFreshAttemptAtResumePositionStartsANewPauseClock(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	f.seedStopped(t, 600, 2*time.Second)
	session := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	report := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 600, Paused: true, AttemptID: session.AttemptID}, false)
	var body map[string]any
	if err := json.Unmarshal(report.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if report.Code != http.StatusOK || body["status"] != "updated" {
		t.Fatalf("fresh resume rejected: %s", report.Body.String())
	}
	state := f.state(t)
	if state.stoppedAt.Valid || !state.pausedSince.Valid || time.Since(state.pausedSince.Time) > time.Second {
		t.Fatalf("fresh attempt did not revive row: %+v", state)
	}
}

func TestRapidReturnToPreviousFileRevivesItsState(t *testing.T) {
	for _, attempts := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy reports", true: "session attempts"}[attempts], func(t *testing.T) {
			f, router, ids := streamAdmissionFixture(t, 0, 2)
			var first string
			for _, file := range []uuid.UUID{ids[0], ids[1], ids[0]} {
				attempt := ""
				if attempts {
					attempt = playbackSessionForTest(t, router, file, "", http.StatusOK).AttemptID
					if first == "" {
						first = attempt
					}
				}
				report := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: file.String(), CurrentTimeSeconds: 600, AttemptID: attempt}, false)
				if report.Code != http.StatusOK {
					t.Fatal(report.Body.String())
				}
			}
			if f.state(t).stoppedAt.Valid {
				t.Fatal("current file remains stopped after rapid return")
			}
			var stopped bool
			if err := f.db.QueryRow(`SELECT stopped_at IS NOT NULL FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.userID, ids[1]).Scan(&stopped); err != nil || !stopped {
				t.Fatalf("outgoing file remains active: %v", err)
			}
			if attempts {
				playbackSessionForTest(t, router, ids[0], first, http.StatusConflict)
			}
		})
	}
}

func TestExplicitStopReleasesStreamCapacity(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 1, 2)
	session := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	report := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 600, Stopped: true, AttemptID: session.AttemptID}, false)
	if report.Code != http.StatusOK {
		t.Fatal(report.Body.String())
	}
	playbackSessionForTest(t, router, ids[1], "", http.StatusOK)
	playbackSessionForTest(t, router, ids[0], session.AttemptID, http.StatusConflict)
}

func TestLateOutgoingStopPreservesPositionWithoutRevivingPlayback(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 2)
	first := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 600, AttemptID: first.AttemptID}, false)
	second := playbackSessionForTest(t, router, ids[1], "", http.StatusOK)
	f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[1].String(), CurrentTimeSeconds: 200, AttemptID: second.AttemptID}, false)
	for _, tc := range []struct {
		position, stored float64
		stopped          bool
		status, reason   string
	}{
		{625, 600, false, "expired", "superseded"},
		{650, 650, true, "updated", ""},
		{675, 650, true, "expired", "ended"},
		{700, 650, false, "expired", "ended"},
	} {
		response := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{
			MediaFileID: ids[0].String(), CurrentTimeSeconds: tc.position,
			Stopped: tc.stopped, Paused: tc.stopped, AttemptID: first.AttemptID,
		}, false)
		var body struct{ Status, Reason string }
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || body.Status != tc.status || body.Reason != tc.reason {
			t.Fatalf("outgoing report at %v answered %s", tc.position, response.Body.String())
		}
		if state := f.state(t); state.position != tc.stored || !state.stoppedAt.Valid || state.paused {
			t.Fatalf("outgoing report at %v changed retirement: %+v", tc.position, state)
		}
	}
	var otherStopped bool
	if err := f.db.QueryRow(`SELECT stopped_at IS NOT NULL FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, f.userID, ids[1]).Scan(&otherStopped); err != nil || otherStopped {
		t.Fatalf("late outgoing report stopped the incoming file: %v", err)
	}
	current := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 800, AttemptID: current.AttemptID}, false)
	f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 900, Stopped: true, AttemptID: first.AttemptID}, false)
	if state := f.state(t); state.position != 800 || state.stoppedAt.Valid {
		t.Fatalf("a superseded attempt changed the replacement: %+v", state)
	}
}

func TestInitialStopKeepsRequestedPositionAndReleasesCapacity(t *testing.T) {
	for _, position := range []float64{0, 600} {
		t.Run(strconv.FormatFloat(position, 'f', 0, 64), func(t *testing.T) {
			f, router, ids := streamAdmissionFixture(t, 1, 2)
			f.seedStopped(t, 600, time.Minute)
			session := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
			response := f.post(t, f.server.updatePlaybackState, PlaybackStateRequest{
				MediaFileID: ids[0].String(), CurrentTimeSeconds: position, Stopped: true, Paused: true, AttemptID: session.AttemptID,
			}, false)
			if response.Code != http.StatusOK {
				t.Fatal(response.Body.String())
			}
			if state := f.state(t); state.position != position || !state.stoppedAt.Valid {
				t.Fatalf("initial stop did not preserve requested position: %+v", state)
			}
			playbackSessionForTest(t, router, ids[1], "", http.StatusOK)
			playbackSessionForTest(t, router, ids[0], session.AttemptID, http.StatusConflict)
		})
	}
}

func TestAutomaticRenewalPreservesThePauseDeadline(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	session := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	request := PlaybackStateRequest{MediaFileID: ids[0].String(), CurrentTimeSeconds: 600, Paused: true, AttemptID: session.AttemptID}
	f.post(t, f.server.updatePlaybackState, request, false)
	f.advance(t, 30*time.Second)
	before := f.state(t).pausedSince
	renewed := playbackSessionForTest(t, router, ids[0], session.AttemptID, http.StatusOK)
	if renewed.AttemptID != session.AttemptID {
		t.Fatal("renewal replaced the logical attempt")
	}
	f.post(t, f.server.updatePlaybackState, request, false)
	if after := f.state(t).pausedSince; after != before {
		t.Fatalf("renewal restarted pause clock: %v -> %v", before, after)
	}
	f.advance(t, time.Minute)
	playbackSessionForTest(t, router, ids[0], session.AttemptID, http.StatusConflict)
	fresh := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	request.AttemptID = fresh.AttemptID
	f.post(t, f.server.updatePlaybackState, request, false)
	if state := f.state(t); state.stoppedAt.Valid || !state.pausedSince.Valid || time.Since(state.pausedSince.Time) > time.Second {
		t.Fatalf("explicit playback did not start fresh: %+v", state)
	}
}

func TestStoppingAnActiveTransferRetainsCapacityUntilItCompletes(t *testing.T) {
	f, _, ids := streamAdmissionFixture(t, 1, 2)
	finish, err := f.server.reserveStream(context.Background(), f.userID, ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	f.server.releaseStreamAdmission(f.userID, ids[0])
	if other, err := f.server.reserveStream(context.Background(), f.userID, ids[1], 1); !errors.Is(err, errStreamLimit) {
		if other != nil {
			other(false)
		}
		t.Fatalf("active transfer lost capacity: %v", err)
	}
	finish(true)
	other, err := f.server.reserveStream(context.Background(), f.userID, ids[1], 1)
	if err != nil {
		t.Fatalf("completed stopped transfer renewed its reservation: %v", err)
	}
	other(false)
}
