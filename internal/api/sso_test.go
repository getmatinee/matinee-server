// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for sign-in through a plugin directory, from account linking and the local switch to the ticket exchange and detach

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// Password provider whose verdicts the test scripts per username
type fakeDirectory struct {
	users    map[string]plugins.Identity
	password string
	calls    int
	down     bool
}

func (d *fakeDirectory) register(t *testing.T) {
	t.Helper()
	provider := &plugins.AuthProvider{PluginID: "test-directory", Name: "Test directory", Authenticate: func(username, password string) (*plugins.Identity, error) {
		d.calls++
		if d.down {
			return nil, errors.New("directory unreachable")
		}
		identity, ok := d.users[username]
		if !ok {
			return nil, plugins.ErrAuthUnknownUser
		}
		if password != d.password {
			return nil, plugins.ErrAuthRejected
		}
		return &identity, nil
	}}
	if err := plugins.RegisterAuthProvider(provider); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { plugins.UnregisterAuthProvider("test-directory") })
}

// The login limiters are shared by every test in the package, and these sign in more often than one address may
func resetLoginLimiter() {
	for _, limiter := range []*rateLimiter{loginLimiter, passwordFailures} {
		limiter.mu.Lock()
		limiter.buckets = map[string]*rateBucket{}
		limiter.mu.Unlock()
	}
}

func (f *authzFixture) loginJSON(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	resetLoginLimiter()
	recorder := f.do(t, http.MethodPost, "/api/auth/login", body, "", false)
	var payload map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
	return recorder.Code, payload
}

func (f *authzFixture) userLink(t *testing.T, username string) (id uuid.UUID, provider, external, hash string) {
	t.Helper()
	err := f.db.QueryRow(`SELECT id, COALESCE(auth_provider, ''), COALESCE(auth_external_id, ''), password_hash FROM users WHERE LOWER(username) = LOWER($1)`, username).
		Scan(&id, &provider, &external, &hash)
	if err != nil {
		t.Fatalf("user %s: %v", username, err)
	}
	return id, provider, external, hash
}

func TestDirectorySignInCreatesAndLinksAccounts(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'sso-grant', 'movie')`, libraryID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	settings := f.server.currentServerSettings()
	settings.DefaultLibraryIDs = []string{libraryID.String()}
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	admin := true
	dir := &fakeDirectory{password: "dir-secret", users: map[string]plugins.Identity{
		"anna":  {ID: "guid-anna", Username: "anna", Email: "anna@example.test", FirstName: "Anna"},
		"boss":  {ID: "guid-boss", Username: "boss", Admin: &admin},
		"local": {ID: "guid-local", Username: "local"},
	}}
	dir.register(t)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM users WHERE auth_provider = 'test-directory' OR username = 'local'`)
	})

	code, payload := f.loginJSON(t, `{"username":"anna","password":"dir-secret"}`)
	if code != http.StatusOK || payload["token"] == nil {
		t.Fatalf("directory sign-in answered %d: %v", code, payload)
	}
	annaID, provider, external, hash := f.userLink(t, "anna")
	if provider != "test-directory" || external != "guid-anna" || hash != directoryPasswordHash {
		t.Errorf("anna is linked as %q/%q with hash %q", provider, external, hash)
	}
	var granted int
	var emailAddr string
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM library_permissions WHERE user_id = $1 AND library_id = $2`, annaID, libraryID).Scan(&granted)
	_ = f.db.QueryRow(`SELECT email FROM users WHERE id = $1`, annaID).Scan(&emailAddr)
	if granted != 1 || emailAddr != "anna@example.test" {
		t.Errorf("anna got %d default grants and email %q", granted, emailAddr)
	}
	if code, _ := f.loginJSON(t, `{"username":"anna","password":"dir-secret"}`); code != http.StatusOK {
		t.Errorf("second sign-in answered %d", code)
	}
	var count int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE LOWER(username) = 'anna'`).Scan(&count)
	if count != 1 {
		t.Errorf("anna exists %d times after two sign-ins", count)
	}

	code, payload = f.loginJSON(t, `{"username":"boss","password":"dir-secret"}`)
	if code != http.StatusOK {
		t.Fatalf("admin sign-in answered %d", code)
	}
	if user, _ := payload["user"].(map[string]any); user["is_admin"] != true {
		t.Errorf("directory admin verdict was not applied: %v", payload["user"])
	}
	if _, _, _, hash := f.userLink(t, "boss"); hash != directoryPasswordHash {
		t.Errorf("boss carries hash %q", hash)
	}

	// Directories may let users choose their names, so a same-named local account is refused and keeps its password
	localHash, _ := bcrypt.GenerateFromPassword([]byte("old-local-pw"), bcrypt.MinCost)
	f.exec(`INSERT INTO users (id, username, email, password_hash, is_admin) VALUES ($1, 'local', 'local@example.test', $2, TRUE)`, uuid.New(), string(localHash))
	if code, _ := f.loginJSON(t, `{"username":"local","password":"old-local-pw"}`); code != http.StatusUnauthorized {
		t.Errorf("the local password signed in with %d while the directory refused it", code)
	}
	if code, payload := f.loginJSON(t, `{"username":"local","password":"dir-secret"}`); code != http.StatusConflict || payload["code"] != ErrDirectoryLocalAccount {
		t.Errorf("directory sign-in for an existing local user answered %d %v", code, payload)
	}
	if _, provider, external, hash := f.userLink(t, "local"); provider != "" || external != "" || hash != string(localHash) {
		t.Errorf("the local account was taken over: %q %q %q", provider, external, hash)
	}
	if code, _ := f.loginJSON(t, `{"username":"local","password":"old-local-pw","local":true}`); code != http.StatusOK {
		t.Errorf("the local password stopped working, answered %d", code)
	}
}

// Nothing about the account changes before its lock and second factor were checked
func TestDirectoryProfileSyncWaitsForTheSecondFactor(t *testing.T) {
	f := newAuthzFixture(t)
	admin := true
	dir := &fakeDirectory{password: "dir-secret", users: map[string]plugins.Identity{
		"guarded": {ID: "guid-guarded", Username: "guarded", FirstName: "Changed", Admin: &admin},
		"barred":  {ID: "guid-barred", Username: "barred", FirstName: "Changed", Admin: &admin},
	}}
	dir.register(t)
	guarded, barred := uuid.New(), uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash, first_name, totp_enabled, auth_provider, auth_external_id) VALUES ($1, 'guarded', 'guarded@example.test', $2, 'Kept', TRUE, 'test-directory', 'guid-guarded')`, guarded, directoryPasswordHash)
	f.exec(`INSERT INTO users (id, username, email, password_hash, first_name, locked, auth_provider, auth_external_id) VALUES ($1, 'barred', 'barred@example.test', $2, 'Kept', TRUE, 'test-directory', 'guid-barred')`, barred, directoryPasswordHash)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id IN ($1, $2)`, guarded, barred) })

	cases := []struct {
		name string
		id   uuid.UUID
		code int
	}{
		{"guarded", guarded, http.StatusOK},
		{"barred", barred, http.StatusForbidden},
	}
	for _, tc := range cases {
		code, payload := f.loginJSON(t, `{"username":"`+tc.name+`","password":"dir-secret"}`)
		if code != tc.code || payload["token"] != nil {
			t.Errorf("%s answered %d %v", tc.name, code, payload)
		}
		var firstName string
		var isAdmin bool
		if err := f.db.QueryRow(`SELECT first_name, is_admin FROM users WHERE id = $1`, tc.id).Scan(&firstName, &isAdmin); err != nil {
			t.Fatal(err)
		}
		if firstName != "Kept" || isAdmin {
			t.Errorf("%s was synced before its checks passed: first name %q, admin %v", tc.name, firstName, isAdmin)
		}
	}
}

func TestLocalSwitchAndUnknownUsersReachLocalAccounts(t *testing.T) {
	f := newAuthzFixture(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("viewer-pw"), bcrypt.MinCost)
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	username := "authz-" + f.viewer.String()
	dir := &fakeDirectory{password: "dir-secret", users: map[string]plugins.Identity{}}
	dir.register(t)

	if code, _ := f.loginJSON(t, `{"username":"`+username+`","password":"viewer-pw","local":true}`); code != http.StatusOK || dir.calls != 0 {
		t.Errorf("local switch answered %d after %d directory calls", code, dir.calls)
	}
	if code, _ := f.loginJSON(t, `{"username":"`+username+`","password":"viewer-pw"}`); code != http.StatusOK || dir.calls != 1 {
		t.Errorf("a client without the switch answered %d after %d directory calls", code, dir.calls)
	}
	if code, _ := f.loginJSON(t, `{"username":"`+username+`","password":"wrong"}`); code != http.StatusUnauthorized {
		t.Errorf("wrong local password answered %d", code)
	}
	if _, provider, _, _ := f.userLink(t, username); provider != "" {
		t.Errorf("an unknown-to-directory user was linked as %q", provider)
	}

	dir.down = true
	if code, payload := f.loginJSON(t, `{"username":"`+username+`","password":"viewer-pw"}`); code != http.StatusServiceUnavailable || payload["code"] != ErrDirectoryUnavailable {
		t.Errorf("an unreachable directory answered %d %v", code, payload)
	}
	if code, _ := f.loginJSON(t, `{"username":"`+username+`","password":"viewer-pw","local":true}`); code != http.StatusOK {
		t.Errorf("local switch answered %d while the directory is down", code)
	}
}

func TestDirectoryLinkConflictAndPasswordSurfaces(t *testing.T) {
	f := newAuthzFixture(t)
	dir := &fakeDirectory{password: "dir-secret", users: map[string]plugins.Identity{
		"taken": {ID: "guid-new", Username: "taken"},
	}}
	dir.register(t)
	takenID := uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash, auth_provider, auth_external_id) VALUES ($1, 'taken', 'taken@example.test', $2, 'other-plugin', 'guid-old')`, takenID, directoryPasswordHash)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, takenID) })

	if code, payload := f.loginJSON(t, `{"username":"taken","password":"dir-secret"}`); code != http.StatusConflict || payload["code"] != ErrDirectoryConflict {
		t.Errorf("a username linked elsewhere answered %d %v", code, payload)
	}

	token := issueTestSession(t, f.server, takenID, "taken", false, "").Token
	body := `{"current_password":"x","new_password":"longer-than-8"}`
	if code := f.do(t, http.MethodPut, "/api/me/password", body, token, false).Code; code != http.StatusForbidden {
		t.Errorf("a linked account changed its password with %d", code)
	}
	adminBody := `{"new_password":"longer-than-8"}`
	if code := f.do(t, http.MethodPut, "/api/admin/users/"+takenID.String()+"/password", adminBody, f.adminToken, false).Code; code != http.StatusForbidden {
		t.Errorf("admin set a password on a linked account with %d", code)
	}
	if code := f.do(t, http.MethodPost, "/api/admin/users/"+takenID.String()+"/detach", `{"new_password":"short"}`, f.adminToken, false).Code; code != http.StatusBadRequest {
		t.Errorf("detach without a real password answered %d", code)
	}
	if code := f.do(t, http.MethodPost, "/api/admin/users/"+takenID.String()+"/detach", adminBody, f.viewerToken, false).Code; code != http.StatusForbidden {
		t.Errorf("a plain user detached an account with %d", code)
	}
	if code := f.do(t, http.MethodPost, "/api/admin/users/"+takenID.String()+"/detach", adminBody, f.adminToken, false).Code; code != http.StatusOK {
		t.Fatalf("detach answered %d", code)
	}
	if _, provider, external, hash := f.userLink(t, "taken"); provider != "" || external != "" || hash == directoryPasswordHash {
		t.Errorf("detach left %q/%q/%q", provider, external, hash)
	}
	if code, _ := f.loginJSON(t, `{"username":"taken","password":"longer-than-8","local":true}`); code != http.StatusOK {
		t.Errorf("the detached account did not sign in locally: %d", code)
	}
	if code := f.do(t, http.MethodPost, "/api/admin/users/"+takenID.String()+"/detach", adminBody, f.adminToken, false).Code; code != http.StatusBadRequest {
		t.Errorf("detaching a local account answered %d", code)
	}
}

func TestSingleSignOnLocksRegistrationAndReset(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	settings := f.server.currentServerSettings()
	settings.AllowSelfRegistration = true
	settings.RequireRegistrationSecret = false
	settings.PublicWebURL = "https://matinee.example.test"
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}

	status := func() map[string]any {
		recorder := f.do(t, http.MethodGet, "/api/auth/status", "", "", false)
		var payload map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
		return payload
	}
	before := status()
	if before["allow_self_registration"] != true || before["password_reset_available"] != true {
		t.Fatalf("status without a provider: %v", before)
	}

	(&fakeDirectory{users: map[string]plugins.Identity{}}).register(t)
	after := status()
	sso, _ := after["sso"].(map[string]any)
	if after["allow_self_registration"] != false || after["password_reset_available"] != false || sso["active"] != true {
		t.Errorf("status with a provider: %v", after)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/registration/start", `{"session_id":"x","email":"new@example.test"}`); code != http.StatusForbidden {
		t.Errorf("registration answered %d while single sign-on is active", code)
	}
	viewerName := "authz-" + f.viewer.String()
	recorder := f.do(t, http.MethodPost, "/api/auth/password-reset", `{"identifier":"`+viewerName+`"}`, "", false)
	var payload map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
	if recorder.Code != http.StatusForbidden || payload["code"] != ErrSSOLocked {
		t.Errorf("password reset answered %d %v while single sign-on is active", recorder.Code, payload)
	}
}

func TestSSOTicketExchange(t *testing.T) {
	f := newAuthzFixture(t)
	provider := &plugins.AuthProvider{PluginID: "test-oidc", Name: "Test IdP", Redirect: true}
	if err := plugins.RegisterAuthProvider(provider); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		plugins.UnregisterAuthProvider("test-oidc")
		_, _ = f.db.Exec(`DELETE FROM users WHERE auth_provider = 'test-oidc'`)
	})

	recorder := f.do(t, http.MethodGet, "/api/auth/status", "", "", false)
	var status map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &status)
	sso, _ := status["sso"].(map[string]any)
	redirects, _ := sso["redirect"].([]any)
	if len(redirects) != 1 {
		t.Fatalf("status lists %d redirect providers: %v", len(redirects), sso)
	}
	if entry, _ := redirects[0].(map[string]any); entry["start_url"] != "http://example.com/api/plugins/test-oidc/callback?start=1" {
		t.Errorf("start url = %v", entry["start_url"])
	}

	ticket := plugins.IssueAuthTicket("test-oidc", plugins.Identity{ID: "sub-1", Username: "Oidc User", Email: "oidc@example.test"})
	exchange := func(body string) (int, map[string]any) {
		resetLoginLimiter()
		recorder := f.do(t, http.MethodPost, "/api/auth/sso/exchange", body, "", false)
		var payload map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
		return recorder.Code, payload
	}
	code, payload := exchange(`{"ticket":"` + ticket + `"}`)
	if code != http.StatusOK || payload["token"] == nil {
		t.Fatalf("exchange answered %d: %v", code, payload)
	}
	if user, _ := payload["user"].(map[string]any); user["username"] != "Oidc.User" {
		t.Errorf("username with a space was not folded: %v", payload["user"])
	}
	if code, payload := exchange(`{"ticket":"` + ticket + `"}`); code != http.StatusUnauthorized || payload["code"] != ErrSSOTicketInvalid {
		t.Errorf("a spent ticket answered %d %v", code, payload)
	}
	if code, _ := exchange(`{"ticket":"made-up"}`); code != http.StatusUnauthorized {
		t.Errorf("an unknown ticket answered %d", code)
	}
}

func TestPasswordProviderRegistrationIsExclusive(t *testing.T) {
	first := &plugins.AuthProvider{PluginID: "dir-a", Name: "A", Authenticate: func(string, string) (*plugins.Identity, error) { return nil, plugins.ErrAuthUnknownUser }}
	second := &plugins.AuthProvider{PluginID: "dir-b", Name: "B", Authenticate: first.Authenticate}
	redirect := &plugins.AuthProvider{PluginID: "idp-a", Name: "IdP", Redirect: true}
	if err := plugins.RegisterAuthProvider(first); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		plugins.UnregisterAuthProvider("dir-a")
		plugins.UnregisterAuthProvider("idp-a")
	})
	if err := plugins.RegisterAuthProvider(second); err == nil {
		t.Error("a second password provider was accepted")
		plugins.UnregisterAuthProvider("dir-b")
	}
	if err := plugins.RegisterAuthProvider(redirect); err != nil {
		t.Errorf("a redirect provider beside a password provider was refused: %v", err)
	}
	if err := plugins.RegisterAuthProvider(first); err != nil {
		t.Errorf("re-registering the same plugin was refused: %v", err)
	}
	if _, ok := plugins.PasswordAuthProvider(); !ok || len(plugins.RedirectAuthProviders()) != 1 || !plugins.SSOActive() {
		t.Error("registry does not report both providers")
	}
}

func TestConcurrentExchangesSpendATicketOnce(t *testing.T) {
	f := newAuthzFixture(t)
	linked := uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash, auth_provider, auth_external_id) VALUES ($1, 'race', 'race@example.test', $2, 'test-race', 'sub-race')`, linked, directoryPasswordHash)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, linked) })
	ticket := plugins.IssueAuthTicket("test-race", plugins.Identity{ID: "sub-race", Username: "race"})
	const clients = 8
	start := make(chan struct{})
	codes := make(chan int, clients)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			<-start
			recorder := httptest.NewRecorder()
			f.server.router.ServeHTTP(recorder, authTestRequest(http.MethodPost, "/api/auth/sso/exchange", `{"ticket":"`+ticket+`"}`))
			codes <- recorder.Code
		})
	}
	close(start)
	wg.Wait()
	close(codes)
	signedIn := 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			signedIn++
		case http.StatusUnauthorized:
		default:
			t.Errorf("exchange answered %d", code)
		}
	}
	var sessions int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM auth_sessions WHERE user_id = $1`, linked).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if signedIn != 1 || sessions != 1 {
		t.Fatalf("one ticket signed in %d times and opened %d sessions", signedIn, sessions)
	}
}

func TestRevokedAdminCannotDetachADirectoryAccount(t *testing.T) {
	f := newAuthzFixture(t)
	linked := uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash, auth_provider, auth_external_id) VALUES ($1, 'linked', 'linked@example.test', $2, 'test-directory', 'guid-linked')`, linked, directoryPasswordHash)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, linked) })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = authTestRequest(http.MethodPost, "/api/admin/users/"+linked.String()+"/detach", `{"new_password":"longer-than-8"}`)
	c.Request.Header.Set("Authorization", "Bearer "+f.adminToken)
	c.Params = gin.Params{{Key: "id", Value: linked.String()}}
	if !f.server.authenticateContext(c) {
		t.Fatal("admin session was refused")
	}
	if err := revokeUserSessions(t.Context(), f.db, f.admin); err != nil {
		t.Fatal(err)
	}
	f.server.detachAdminUserDirectory(c)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("a revoked admin detached an account with %d", recorder.Code)
	}
	if _, provider, _, _ := f.userLink(t, "linked"); provider != "test-directory" {
		t.Fatalf("the account was detached to provider %q", provider)
	}
}

func TestAnAdminLinksALocalAccountForItsFirstDirectorySignIn(t *testing.T) {
	f := newAuthzFixture(t)
	dir := &fakeDirectory{password: "dir-secret", users: map[string]plugins.Identity{
		"carla":   {ID: "guid-carla", Username: "carla"},
		"guarded": {ID: "guid-guarded", Username: "guarded"},
	}}
	dir.register(t)
	localHash, _ := bcrypt.GenerateFromPassword([]byte("old-local-pw"), bcrypt.MinCost)
	carla, guarded := uuid.New(), uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, 'carla', 'carla@example.test', $2)`, carla, string(localHash))
	f.exec(`INSERT INTO users (id, username, email, password_hash, totp_enabled) VALUES ($1, 'guarded', 'guarded@example.test', $2, TRUE)`, guarded, string(localHash))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id IN ($1, $2)`, carla, guarded) })
	link := func(id uuid.UUID, provider, token string) int {
		return f.do(t, http.MethodPost, "/api/admin/users/"+id.String()+"/link", `{"provider":"`+provider+`"}`, token, false).Code
	}

	refusals := []struct {
		name  string
		id    uuid.UUID
		prov  string
		token string
		want  int
	}{
		{"a provider that is not running", carla, "elsewhere", f.adminToken, http.StatusBadRequest},
		{"the admin's own account", f.admin, "test-directory", f.adminToken, http.StatusBadRequest},
		{"a non-admin caller", carla, "test-directory", f.viewerToken, http.StatusForbidden},
	}
	for _, tc := range refusals {
		if code := link(tc.id, tc.prov, tc.token); code != tc.want {
			t.Errorf("%s answered %d, want %d", tc.name, code, tc.want)
		}
	}
	if code, payload := f.loginJSON(t, `{"username":"carla","password":"dir-secret"}`); code != http.StatusConflict || payload["code"] != ErrDirectoryLocalAccount {
		t.Fatalf("an unmarked local account answered %d %v", code, payload)
	}

	if code := link(carla, "test-directory", f.adminToken); code != http.StatusOK {
		t.Fatalf("linking answered %d", code)
	}
	if code := link(carla, "test-directory", f.adminToken); code != http.StatusBadRequest {
		t.Errorf("linking twice answered %d", code)
	}
	if _, provider, external, hash := f.userLink(t, "carla"); provider != "test-directory" || external != "" || hash != directoryPasswordHash {
		t.Errorf("marked account is %q/%q with hash %q", provider, external, hash)
	}
	if code, payload := f.loginJSON(t, `{"username":"carla","password":"old-local-pw","local":true}`); code != http.StatusForbidden || payload["code"] != ErrDirectoryAccount {
		t.Errorf("the local password still works after marking, %d %v", code, payload)
	}
	if code, _ := f.loginJSON(t, `{"username":"carla","password":"dir-secret"}`); code != http.StatusOK {
		t.Fatalf("the first directory sign-in answered %d", code)
	}
	if id, _, external, _ := f.userLink(t, "carla"); id != carla || external != "guid-carla" {
		t.Errorf("the sign-in landed on %v with id %q, want the marked account", id, external)
	}
	dir.users["carla"] = plugins.Identity{ID: "guid-impostor", Username: "carla"}
	if code, payload := f.loginJSON(t, `{"username":"carla","password":"dir-secret"}`); code != http.StatusConflict || payload["code"] != ErrDirectoryConflict {
		t.Errorf("a second identity of the same name answered %d %v", code, payload)
	}

	if code := link(guarded, "test-directory", f.adminToken); code != http.StatusOK {
		t.Fatalf("linking the guarded account answered %d", code)
	}
	if code, payload := f.loginJSON(t, `{"username":"guarded","password":"dir-secret"}`); code != http.StatusOK || payload["two_factor_required"] != true {
		t.Fatalf("the guarded account answered %d %v", code, payload)
	}
	if _, _, external, _ := f.userLink(t, "guarded"); external != "" {
		t.Errorf("the account took directory id %q before its second factor", external)
	}
}
