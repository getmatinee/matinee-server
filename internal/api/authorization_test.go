// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the authorization guarding the adjacent-playable lookups, and the fixture other route tests share

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type authzFixture struct {
	server          *Server
	db              *sql.DB
	admin           uuid.UUID
	adminToken      string
	viewer          uuid.UUID
	viewerToken     string
	kidsAdmin       AuthResponse
	kidsAdminToken  string
	kidsViewerToken string
	kidsDevice      string
	exec            func(query string, args ...any)
}

// Real route table over the scratch database with an admin, a plain user and a device already in kids mode
func newAuthzFixture(t *testing.T) *authzFixture {
	t.Helper()
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)

	server := &Server{
		db:         db,
		config:     &config.Config{JWTSecret: "authz-test-secret"},
		router:     gin.New(),
		streamAuth: map[string]streamAuthEntry{},
	}
	server.setupRoutes()

	f := &authzFixture{server: server, db: db, admin: uuid.New(), viewer: uuid.New()}
	f.exec = func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}

	for _, account := range []struct {
		id      uuid.UUID
		isAdmin bool
		token   *string
	}{{f.admin, true, &f.adminToken}, {f.viewer, false, &f.viewerToken}} {
		name := "authz-" + account.id.String()
		f.exec(`INSERT INTO users (id, username, email, password_hash, is_admin) VALUES ($1, $2, $3, 'x', $4)`,
			account.id, name, name+"@example.test", account.isAdmin)
		*account.token = issueTestSession(t, server, account.id, name, account.isAdmin, "").Token
		t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id = $1`, account.id) })
	}

	f.kidsDevice = uuid.NewString()
	f.kidsAdmin = issueTestSession(t, server, f.admin, "authz-"+f.admin.String(), true, webDevicePrefix+f.kidsDevice)
	f.kidsAdminToken = f.kidsAdmin.Token
	f.kidsViewerToken = issueTestSession(t, server, f.viewer, "authz-"+f.viewer.String(), false, webDevicePrefix+f.kidsDevice).Token
	for _, account := range []uuid.UUID{f.admin, f.viewer} {
		f.exec(`INSERT INTO device_kids_mode (device_id, user_id, active) VALUES ($1, $2, TRUE)`,
			webDevicePrefix+f.kidsDevice, account)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM device_kids_mode WHERE device_id = $1`, webDevicePrefix+f.kidsDevice)
	})
	return f
}

// An empty device id stands for a browser that sends no device header
func issueTestSession(t *testing.T, s *Server, id uuid.UUID, name string, isAdmin bool, deviceID string) AuthResponse {
	t.Helper()
	if deviceID == "" {
		deviceID = webDevicePrefix + uuid.NewString()
	}
	session, err := s.issueSession(t.Context(), s.db, models.User{ID: id, Username: name, IsAdmin: isAdmin}, deviceID)
	if err != nil {
		t.Fatalf("issue session: %v", err)
	}
	return session
}

func (f *authzFixture) do(t *testing.T, method, path, body, token string, kids bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if kids {
		switch token {
		case f.adminToken:
			token = f.kidsAdminToken
		case f.viewerToken:
			token = f.kidsViewerToken
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if kids {
		req.Header.Set(deviceHeader, f.kidsDevice)
	}
	recorder := httptest.NewRecorder()
	f.server.router.ServeHTTP(recorder, req)
	return recorder
}

func (f *authzFixture) seedLibrary(t *testing.T, granted bool) uuid.UUID {
	t.Helper()
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'authz-scratch', 'movie')`, libraryID)
	if granted {
		f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, f.viewer)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	return libraryID
}

func (f *authzFixture) seedMedia(t *testing.T, libraryID uuid.UUID, mediaType string) uuid.UUID {
	t.Helper()
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Authz Title', $3)`,
		mediaID, libraryID, mediaType)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM tv_episodes WHERE media_file_id IN (SELECT id FROM media_files WHERE media_id = $1)`, mediaID)
		_, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
	})
	return mediaID
}

func (f *authzFixture) seedFile(t *testing.T, mediaID uuid.UUID, part int) uuid.UUID {
	t.Helper()
	fileID := uuid.New()
	f.exec(`INSERT INTO media_files (id, media_id, file_path, track_number, duration_seconds) VALUES ($1, $2, $3, $4, 3600)`,
		fileID, mediaID, fmt.Sprintf("movies/%s-part%d.mkv", mediaID, part), part)
	return fileID
}

// Hands back both file ids in play order
func (f *authzFixture) seedFilmParts(t *testing.T, libraryID uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, "movie")
	return f.seedFile(t, mediaID, 1), f.seedFile(t, mediaID, 2)
}

func (f *authzFixture) seedEpisodes(t *testing.T, libraryID uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, "tv_series")
	seriesID, seasonID := uuid.New(), uuid.New()
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID)
	f.exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)
	first, second := f.seedFile(t, mediaID, 1), f.seedFile(t, mediaID, 2)
	for number, fileID := range map[int]uuid.UUID{1: first, 2: second} {
		f.exec(`INSERT INTO tv_episodes (season_id, episode_number, title, media_file_id) VALUES ($1, $2, $3, $4)`,
			seasonID, number, fmt.Sprintf("Authz Episode %d", number), fileID)
	}
	return first, second
}

func (f *authzFixture) playbackGet(t *testing.T, handler gin.HandlerFunc, fileID uuid.UUID, kids bool) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/next/"+fileID.String(), nil)
	c.Params = gin.Params{{Key: "media_file_id", Value: fileID.String()}}
	c.Set("user_id", f.viewer.String())
	if kids {
		c.Set("kids_mode_active", true)
	}
	handler(c)
	return recorder
}

func TestAdjacentPlayableNeedsFileAccess(t *testing.T) {
	t.Run("a granted film hands over to its next part", func(t *testing.T) {
		f := newAuthzFixture(t)
		first, second := f.seedFilmParts(t, f.seedLibrary(t, true))

		recorder := f.playbackGet(t, f.server.getNextPlayable, first, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), second.String()) {
			t.Errorf("the part handover lost its successor: %s", recorder.Body.String())
		}
	})

	t.Run("a granted series hands over to its next episode", func(t *testing.T) {
		f := newAuthzFixture(t)
		first, second := f.seedEpisodes(t, f.seedLibrary(t, true))

		recorder := f.playbackGet(t, f.server.getNextPlayable, first, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), second.String()) {
			t.Errorf("the episode handover lost its successor: %s", recorder.Body.String())
		}
	})

	t.Run("the previous part of a granted film is still resolved", func(t *testing.T) {
		f := newAuthzFixture(t)
		first, second := f.seedFilmParts(t, f.seedLibrary(t, true))

		recorder := f.playbackGet(t, f.server.getPrevPlayable, second, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("answered %d: %s", recorder.Code, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), first.String()) {
			t.Errorf("the backwards handover lost its predecessor: %s", recorder.Body.String())
		}
	})

	// The handler answers a film part from one branch and an episode from another, so both are checked
	denials := []struct {
		name  string
		seed  func(*authzFixture, *testing.T, uuid.UUID) (uuid.UUID, uuid.UUID)
		kids  bool
		grant bool
	}{
		{"a film part in a library the user was never granted", (*authzFixture).seedFilmParts, false, false},
		{"an episode in a library the user was never granted", (*authzFixture).seedEpisodes, false, false},
		{"a film part while the device is in kids mode", (*authzFixture).seedFilmParts, true, true},
		{"an episode while the device is in kids mode", (*authzFixture).seedEpisodes, true, true},
	}
	for _, tc := range denials {
		for _, direction := range []struct {
			key     string
			handler func(*Server) gin.HandlerFunc
		}{
			{"next", func(s *Server) gin.HandlerFunc { return s.getNextPlayable }},
			{"prev", func(s *Server) gin.HandlerFunc { return s.getPrevPlayable }},
		} {
			t.Run(tc.name+" is not found by "+direction.key, func(t *testing.T) {
				f := newAuthzFixture(t)
				first, second := tc.seed(f, t, f.seedLibrary(t, tc.grant))
				fileID := first
				if direction.key == "prev" {
					fileID = second
				}

				recorder := f.playbackGet(t, direction.handler(f.server), fileID, tc.kids)
				if recorder.Code != http.StatusNotFound {
					t.Fatalf("answered %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
				}
				// Denied ids must look the same on every by-file-id endpoint, or the difference reveals the file
				markers := f.playbackGet(t, f.server.getPlaybackMarkers, fileID, tc.kids)
				if markers.Code != recorder.Code || markers.Body.String() != recorder.Body.String() {
					t.Errorf("the refusal reads %d %s, markers answer %d %s",
						recorder.Code, recorder.Body.String(), markers.Code, markers.Body.String())
				}
			})
		}
	}
}

// Previews ride the same token as the segments, so a revoked grant must stop them too
func TestTrickplayRevalidatesTheGrant(t *testing.T) {
	cases := []struct {
		name     string
		granted  bool
		wantCode int
	}{
		{"a live grant still reaches the manifest", true, http.StatusOK},
		{"a token whose grant is gone is refused", false, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			fileID := f.seedFile(t, f.seedMedia(t, f.seedLibrary(t, tc.granted), "movie"), 1)
			token, err := f.server.signStreamToken(streamTokenClaims{
				FileID:        fileID.String(),
				UserID:        f.viewer.String(),
				AuthSessionID: liveAuthSession(t, f.db, f.viewer),
			}, time.Now())
			if err != nil {
				t.Fatalf("sign stream token: %v", err)
			}

			recorder := httptest.NewRecorder()
			f.server.router.ServeHTTP(recorder, httptest.NewRequest(
				http.MethodGet, "/api/trickplay/"+fileID.String()+"/manifest?token="+token, nil))
			if recorder.Code != tc.wantCode {
				t.Fatalf("answered %d, want %d: %s", recorder.Code, tc.wantCode, recorder.Body.String())
			}
		})
	}
}

// Kids mode hides the admin surfaces on that device, so their data routes and feeds refuse it too
func TestAdminFeedsRefuseADeviceInKidsMode(t *testing.T) {
	f := newAuthzFixture(t)
	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/jobs"},
		{http.MethodGet, "/api/libraries/" + uuid.NewString() + "/jobs/" + uuid.NewString()},
		{http.MethodPost, "/api/plugins/demo/hook/status"},
		{http.MethodGet, "/api/trickplay/" + uuid.NewString() + "/manifest"},
	}
	for _, route := range routes {
		if code := f.do(t, route.method, route.path, "", f.adminToken, true).Code; code != http.StatusForbidden {
			t.Errorf("%s %s from a kids device answered %d, want 403", route.method, route.path, code)
		}
	}
	if code := f.do(t, http.MethodGet, "/api/jobs", "", f.adminToken, false).Code; code != http.StatusOK {
		t.Errorf("the job list outside kids mode answered %d", code)
	}

	socket := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/ws/jobs", nil)
		req.Header.Set("Sec-WebSocket-Protocol", "matinee, token."+token)
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		return recorder.Code
	}
	if code := socket(f.kidsAdminToken); code != http.StatusForbidden {
		t.Errorf("the jobs feed from a kids device answered %d, want 403", code)
	}
	if code := socket(f.adminToken); code == http.StatusForbidden {
		t.Error("the jobs feed refused a device outside kids mode")
	}
}

// Every listing runs its query through the content filter, so a request without an account must match nothing
func TestContentFilterWithoutAnAccountMatchesNothing(t *testing.T) {
	f := newAuthzFixture(t)
	f.seedMedia(t, f.seedLibrary(t, true), "movie")
	cases := []struct {
		name    string
		userID  string
		visible bool
	}{
		{"a viewer sees the granted title", f.viewer.String(), true},
		{"a request without an account sees nothing", "", false},
	}
	for _, tc := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/api/media", nil)
		if tc.userID != "" {
			c.Set("user_id", tc.userID)
		}
		query, args := f.server.appendContentFilters(c, `SELECT COUNT(*) FROM media m WHERE m.title = 'Authz Title'`, nil, defaultMediaCols)
		var n int
		if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (n > 0) != tc.visible {
			t.Errorf("%s: %d titles matched", tc.name, n)
		}
	}
}
