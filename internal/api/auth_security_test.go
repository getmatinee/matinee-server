// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Authentication regressions exercise credential revocation, device policy and concurrent account changes

package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func TestConcurrentBootstrapCreatesOneAdministrator(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`DELETE FROM users`)
	const clients = 8
	start := make(chan struct{})
	responses := make(chan int, clients)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			<-start
			recorder := httptest.NewRecorder()
			request := authTestRequest(http.MethodPost, "/api/auth/register", fmt.Sprintf(`{"username":"bootstrap-%d","email":"bootstrap-%d@example.test","password":"long-enough-password"}`, i, i))
			f.server.router.ServeHTTP(recorder, request)
			responses <- recorder.Code
		})
	}
	close(start)
	wg.Wait()
	close(responses)
	successes := 0
	for code := range responses {
		switch code {
		case http.StatusCreated:
			successes++
		case http.StatusForbidden:
		default:
			t.Errorf("registration answered %d", code)
		}
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin = TRUE`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if successes != 1 || count != 1 {
		t.Fatalf("%d successful registrations created %d administrators", successes, count)
	}
}

func TestAccountTransactionsRunOneAtATime(t *testing.T) {
	db := dbtest.Open(t)
	first, err := accountTransaction(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() {
		second, err := accountTransaction(t.Context(), db)
		if err == nil {
			_ = second.Rollback()
		}
		started <- err
	}()
	select {
	case err := <-started:
		t.Fatalf("second account transaction started while the first was open: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_ = first.Rollback()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

func (f *authzFixture) resetToken(t *testing.T) string {
	t.Helper()
	token := uuid.NewString()
	f.exec(`INSERT INTO password_resets (user_id, token_hash, expires_at) VALUES ($1, $2, $3)`, f.viewer, sha256Hex(token), time.Now().Add(time.Hour))
	return token
}

func (f *authzFixture) completeReset(token, password string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := authTestRequest(http.MethodPost, "/api/auth/password-reset/complete", fmt.Sprintf(`{"token":%q,"password":%q}`, token, password))
	f.server.router.ServeHTTP(recorder, request)
	return recorder
}

func TestCredentialRecoveryRevokesWebAndNativeSessions(t *testing.T) {
	for _, action := range []string{"email reset", "password change", "administrator reset"} {
		t.Run(action, func(t *testing.T) {
			f := newAuthzFixture(t)
			hash, err := bcrypt.GenerateFromPassword([]byte("old-password"), bcrypt.MinCost)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
			refresh := newRefreshToken(t, f)
			device := deviceTokenPrefix + uuid.NewString()
			f.exec(`INSERT INTO device_tokens (user_id, name, token_hash) VALUES ($1, 'Phone', $2)`, f.viewer, sha256Hex(device))
			var response *httptest.ResponseRecorder
			switch action {
			case "email reset":
				response = f.completeReset(f.resetToken(t), "new-password")
			case "password change":
				response = f.do(t, http.MethodPut, "/api/me/password", `{"current_password":"old-password","new_password":"new-password"}`, f.viewerToken, false)
			case "administrator reset":
				response = f.do(t, http.MethodPut, "/api/admin/users/"+f.viewer.String()+"/password", `{"new_password":"new-password"}`, f.adminToken, false)
			}
			if response.Code != http.StatusOK {
				t.Fatalf("credential change answered %d: %s", response.Code, response.Body.String())
			}
			for _, credential := range []string{f.viewerToken, device} {
				if response := f.do(t, http.MethodGet, "/api/me/account", "", credential, false); response.Code != http.StatusUnauthorized {
					t.Errorf("old credential answered %d", response.Code)
				}
			}
			if response := refreshRequest(f.server, refresh); response.Code != http.StatusUnauthorized {
				t.Errorf("old refresh token answered %d", response.Code)
			}
		})
	}
}

func TestResetConsumptionAndCredentialRevocationAreAtomic(t *testing.T) {
	for _, fault := range []struct{ table, operation string }{
		{"password_resets", "UPDATE"}, {"users", "UPDATE"}, {"auth_sessions", "DELETE"}, {"device_tokens", "DELETE"},
	} {
		t.Run(fault.table, func(t *testing.T) {
			f := newAuthzFixture(t)
			token := f.resetToken(t)
			f.exec(`INSERT INTO device_tokens (user_id, name, token_hash) VALUES ($1, 'Phone', $2)`, f.viewer, uuid.NewString())
			removeFault := dbtest.FailWrites(t, f.db, fault.table, fault.operation)
			response := f.completeReset(token, "new-password")
			removeFault()
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("storage failure answered %d: %s", response.Code, response.Body.String())
			}
			var hash string
			if err := f.db.QueryRow(`SELECT password_hash FROM users WHERE id = $1`, f.viewer).Scan(&hash); err != nil {
				t.Fatal(err)
			}
			if hash != "x" {
				t.Fatal("failed reset changed the password")
			}
			if response := f.do(t, http.MethodGet, "/api/me/account", "", f.viewerToken, false); response.Code != http.StatusOK {
				t.Fatal("failed reset revoked the previous session")
			}
			if response := f.completeReset(token, "new-password"); response.Code != http.StatusOK {
				t.Fatalf("retry answered %d: %s", response.Code, response.Body.String())
			}
			if response := f.completeReset(token, "replayed-password"); response.Code != http.StatusUnauthorized {
				t.Fatalf("consumed link answered %d", response.Code)
			}
		})
	}
}

func TestConcurrentPasswordResetConsumesLinkOnce(t *testing.T) {
	f := newAuthzFixture(t)
	token := f.resetToken(t)
	start := make(chan struct{})
	results := make(chan int, 4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			<-start
			results <- f.completeReset(token, "new-password").Code
		})
	}
	close(start)
	wg.Wait()
	close(results)
	succeeded := 0
	for code := range results {
		if code == http.StatusOK {
			succeeded++
		} else if code != http.StatusUnauthorized {
			t.Errorf("reset answered %d", code)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d requests consumed one reset token", succeeded)
	}
}

func TestLogoutRevokesTheAccessSession(t *testing.T) {
	f := newAuthzFixture(t)
	if response := logoutRequest(f.server, "", "Bearer "+f.viewerToken); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	if response := f.do(t, http.MethodGet, "/api/me/account", "", f.viewerToken, false); response.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out access token answered %d", response.Code)
	}
	if response := f.do(t, http.MethodGet, "/api/me/account", "", f.adminToken, false); response.Code != http.StatusOK {
		t.Fatal("logging out one session revoked another user")
	}
}

func TestKidsPolicyUsesCredentialDeviceIdentity(t *testing.T) {
	f := newAuthzFixture(t)
	device := deviceTokenPrefix + uuid.NewString()
	f.exec(`INSERT INTO device_tokens (user_id, name, token_hash, device_id) VALUES ($1, 'Kids tablet', $2, $3)`, f.admin, sha256Hex(device), webDevicePrefix+f.kidsDevice)
	for _, credential := range []string{f.kidsAdminToken, device} {
		for _, header := range []string{"", "invalid", uuid.NewString()} {
			request := authTestRequest(http.MethodGet, "/api/admin/users", "")
			request.Header.Set("Authorization", "Bearer "+credential)
			request.Header.Set(deviceHeader, header)
			recorder := httptest.NewRecorder()
			f.server.router.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusForbidden {
				t.Errorf("kids credential with device header %q answered %d", header, recorder.Code)
			}
		}
	}
	refreshed := refreshRequest(f.server, f.kidsAdmin.RefreshToken)
	if refreshed.Code != http.StatusOK {
		t.Fatal(refreshed.Body.String())
	}
	var payload AuthResponse
	if err := json.Unmarshal(refreshed.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response := f.do(t, http.MethodGet, "/api/admin/users", "", payload.Token, false); response.Code != http.StatusForbidden {
		t.Fatalf("refresh removed the kids restriction: %d", response.Code)
	}
}

func TestLastUnlockedAdministratorCannotBeLockedOrDemoted(t *testing.T) {
	for _, body := range []string{`{"locked":true}`, `{"is_admin":false}`} {
		f := newAuthzFixture(t)
		f.exec(`UPDATE users SET is_admin = TRUE, locked = TRUE WHERE id = $1`, f.viewer)
		response := f.do(t, http.MethodPut, "/api/admin/users/"+f.admin.String(), body, f.adminToken, false)
		if response.Code != http.StatusForbidden {
			t.Fatalf("removing the last unlocked administrator answered %d", response.Code)
		}
	}
}

func TestConcurrentAdministratorChangesPreserveAccess(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`UPDATE users SET is_admin = TRUE WHERE id = $1`, f.viewer)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range []uuid.UUID{f.admin, f.viewer} {
		wg.Go(func() {
			<-start
			recorder := httptest.NewRecorder()
			request := authTestRequest(http.MethodPut, "/api/admin/users/"+id.String(), `{"locked":true}`)
			request.Header.Set("Authorization", "Bearer "+f.adminToken)
			f.server.router.ServeHTTP(recorder, request)
		})
	}
	close(start)
	wg.Wait()
	var remaining int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin = TRUE AND NOT locked`).Scan(&remaining); err != nil || remaining == 0 {
		t.Fatalf("remaining unlocked administrators = %d: %v", remaining, err)
	}
}

func TestOnlyTheLastUnlockedAdministratorIsSole(t *testing.T) {
	cases := []struct {
		name          string
		viewerAdmin   bool
		viewerLocked  bool
		adminLocked   bool
		subjectViewer bool
		want          bool
	}{
		{"the only administrator is sole", false, false, false, false, true},
		{"an administrator beside another unlocked one is not sole", true, false, false, false, false},
		{"a locked second administrator leaves the first sole", true, true, false, false, true},
		{"a locked administrator is never sole", true, false, true, false, false},
		{"a plain user is never sole", false, false, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			f.exec(`UPDATE users SET is_admin = $2, locked = $3 WHERE id = $1`, f.viewer, tc.viewerAdmin, tc.viewerLocked)
			f.exec(`UPDATE users SET locked = $2 WHERE id = $1`, f.admin, tc.adminLocked)
			subject := f.admin
			if tc.subjectViewer {
				subject = f.viewer
			}
			sole, err := soleUnlockedAdmin(t.Context(), f.db, subject)
			if err != nil || sole != tc.want {
				t.Fatalf("sole = %v, %v, want %v", sole, err, tc.want)
			}
		})
	}
	f := newAuthzFixture(t)
	if _, err := soleUnlockedAdmin(t.Context(), f.db, uuid.New()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a missing account answered %v", err)
	}
}

func TestAccountIdentityIsUniqueIgnoringCase(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`UPDATE users SET username = 'CaseSensitive' WHERE id = $1`, f.admin)
	response := f.do(t, http.MethodPut, "/api/admin/users/"+f.viewer.String(), `{"username":"casesensitive"}`, f.adminToken, false)
	if response.Code != http.StatusConflict {
		t.Fatalf("case-variant rename answered %d", response.Code)
	}
	for _, column := range []string{"username", "email"} {
		var value string
		if err := f.db.QueryRow(`SELECT `+column+` FROM users WHERE id = $1`, f.admin).Scan(&value); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`UPDATE users SET `+column+` = $2 WHERE id = $1`, f.viewer, strings.ToUpper(value)); err == nil {
			t.Errorf("database accepted duplicate normalized %s", column)
		}
	}
}

func TestLoginCannotIssueSessionFromRetiredPassword(t *testing.T) {
	f := newAuthzFixture(t)
	verified, err := f.server.loginAccountByID(f.viewer)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = 'replacement-hash' WHERE id = $1`, f.viewer)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = authTestRequest(http.MethodPost, "/api/auth/login", "")
	if f.server.finishLogin(c, verified, signInMethodPassword, "", nil) || recorder.Code != http.StatusUnauthorized {
		t.Fatalf("retired password minted a session: %d", recorder.Code)
	}
}

func TestLoginFailsWhenTheRefreshTokenCannotBeStored(t *testing.T) {
	f := newAuthzFixture(t)
	verified, err := f.server.loginAccountByID(f.viewer)
	if err != nil {
		t.Fatal(err)
	}
	countSessions := func() int {
		var n int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM auth_sessions WHERE user_id = $1`, f.viewer).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := countSessions()
	remove := dbtest.FailWrites(t, f.db, "refresh_tokens", "INSERT")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = authTestRequest(http.MethodPost, "/api/auth/login", "")
	issued := f.server.finishLogin(c, verified, signInMethodPassword, "", nil)
	remove()
	if issued || recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("login without a refresh token answered %d", recorder.Code)
	}
	if after := countSessions(); after != before {
		t.Fatalf("failed login left %d sessions behind", after-before)
	}
}

func TestRevokedRequestCannotChangePasswordOrMintDevice(t *testing.T) {
	for _, action := range []string{"password", "device"} {
		t.Run(action, func(t *testing.T) {
			f := newAuthzFixture(t)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = authTestRequest(http.MethodPost, "/api/me/devices", `{"name":"Phone"}`)
			c.Request.Header.Set("Authorization", "Bearer "+f.viewerToken)
			if !f.server.authenticateContext(c) {
				t.Fatal("initial session was refused")
			}
			if response := f.completeReset(f.resetToken(t), "recovered-password"); response.Code != http.StatusOK {
				t.Fatal(response.Body.String())
			}
			switch action {
			case "password":
				if _, err := f.server.updatePassword(c, f.viewer, "stale-request-hash", "x"); !errors.Is(err, errSessionChanged) {
					t.Fatalf("stale password update returned %v", err)
				}
			case "device":
				f.server.createMyDevice(c)
				if recorder.Code != http.StatusUnauthorized {
					t.Fatalf("stale device creation answered %d", recorder.Code)
				}
			}
		})
	}
}

func TestLogoutStorageFailureDoesNotReportSuccess(t *testing.T) {
	f := newAuthzFixture(t)
	refresh := newRefreshToken(t, f)
	remove := dbtest.FailWrites(t, f.db, "auth_sessions", "DELETE")
	response := logoutRequest(f.server, refresh, "")
	remove()
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed revocation answered %d", response.Code)
	}
	if response := logoutRequest(f.server, refresh, ""); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	if response := refreshRequest(f.server, refresh); response.Code != http.StatusUnauthorized {
		t.Fatal("logout retry left the session active")
	}
}

func TestRevocationStopsCachedStreamAuthorization(t *testing.T) {
	for _, credential := range []string{"browser", "native"} {
		t.Run(credential, func(t *testing.T) {
			f := newAuthzFixture(t)
			fileID := f.seedFile(t, f.seedMedia(t, f.seedLibrary(t, true), "movie"), 1)
			claims := &streamTokenClaims{UserID: f.viewer.String(), FileID: fileID.String(), DeviceID: webDevicePrefix + uuid.NewString()}
			if credential == "browser" {
				_, session, ok := f.server.sessionTokenUser(f.viewerToken)
				if !ok {
					t.Fatal("browser session was refused")
				}
				claims.AuthSessionID = sessionIDFromClaims(session).String()
			} else {
				claims.DeviceTokenID = uuid.NewString()
				f.exec(`INSERT INTO device_tokens (id, user_id, name, token_hash, device_id) VALUES ($1, $2, 'Phone', $3, $4)`, claims.DeviceTokenID, f.viewer, uuid.NewString(), claims.DeviceID)
			}
			if !f.server.streamAccessStillValid(claims) {
				t.Fatal("live stream was refused")
			}
			if err := revokeUserSessions(t.Context(), f.db, f.viewer); err != nil {
				t.Fatal(err)
			}
			if f.server.streamAccessStillValid(claims) {
				t.Fatal("cached stream authorization outlived its credential")
			}
		})
	}
}

func TestRevokedDeviceCannotMintAnotherCredential(t *testing.T) {
	f := newAuthzFixture(t)
	deviceID := uuid.New()
	token := deviceTokenPrefix + uuid.NewString()
	f.exec(`INSERT INTO device_tokens (id, user_id, name, token_hash) VALUES ($1, $2, 'Phone', $3)`, deviceID, f.viewer, sha256Hex(token))
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = authTestRequest(http.MethodPost, "/api/me/devices", `{"name":"Another phone"}`)
	c.Request.Header.Set("Authorization", "Bearer "+token)
	if !f.server.authenticateContext(c) {
		t.Fatal("device was refused before revocation")
	}
	if response := f.do(t, http.MethodDelete, "/api/me/devices/"+deviceID.String(), "", f.viewerToken, false); response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	f.server.createMyDevice(c)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("revoked device minted another credential: %d", recorder.Code)
	}
}
