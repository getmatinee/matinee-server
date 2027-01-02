// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the self-registration PIN step and the limiter in front of it

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func (f *authzFixture) verifyPin(t *testing.T, sessionID uuid.UUID, pin string) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"session_id":%q,"pin":%q}`, sessionID, pin)
	recorder := f.do(t, http.MethodPost, "/api/auth/registration/verify-pin", body, "", false)
	var payload struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
	return recorder.Code, payload.Code
}

func TestRegistrationPinAnswersWithCatalogCodes(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)

	secretOnly := uuid.New()
	f.exec(`INSERT INTO registration_sessions (id, secret_validated, expires_at) VALUES ($1, TRUE, $2)`,
		secretOnly, time.Now().Add(time.Hour))
	hash, err := bcrypt.GenerateFromPassword([]byte("123456"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	withPin := uuid.New()
	f.exec(`INSERT INTO registration_sessions (id, email, pin_hash, secret_validated, expires_at) VALUES ($1, 'pin@example.test', $2, TRUE, $3)`,
		withPin, string(hash), time.Now().Add(time.Hour))
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM registration_sessions WHERE id IN ($1, $2)`, secretOnly, withPin)
	})

	cases := []struct {
		name     string
		session  uuid.UUID
		pin      string
		wantCode int
		wantKey  string
	}{
		{"a session that never received a PIN is expired, not a database error", secretOnly, "123456", http.StatusUnauthorized, ErrSessionExpired},
		{"an unknown session is expired", uuid.New(), "123456", http.StatusUnauthorized, ErrSessionExpired},
		{"a wrong guess names the PIN", withPin, "654321", http.StatusUnauthorized, ErrInvalidPIN},
		{"the right PIN verifies", withPin, "123456", http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, key := f.verifyPin(t, tc.session, tc.pin)
			if status != tc.wantCode || key != tc.wantKey {
				t.Fatalf("got %d %q, want %d %q", status, key, tc.wantCode, tc.wantKey)
			}
		})
	}
}

func TestRegistrationStepsTripTheLimiter(t *testing.T) {
	f := newAuthzFixture(t)
	for _, path := range []string{
		"/api/auth/registration/validate-secret",
		"/api/auth/registration/start",
		"/api/auth/registration/verify-pin",
		"/api/auth/registration/complete",
	} {
		t.Run(path, func(t *testing.T) {
			resetLoginLimiter()
			t.Cleanup(resetLoginLimiter)
			var last int
			var payload map[string]any
			for range 11 {
				recorder := f.do(t, http.MethodPost, path, `{}`, "", false)
				last = recorder.Code
				payload = nil
				_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
			}
			if last != http.StatusTooManyRequests || payload["code"] != ErrTooManyAttempts {
				t.Fatalf("eleventh attempt answered %d %v, want 429 with %s", last, payload, ErrTooManyAttempts)
			}
		})
	}
}

func TestCompletedRegistrationSignsInLikeALogin(t *testing.T) {
	f := newAuthzFixture(t)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	settings := f.server.currentServerSettings()
	settings.AllowSelfRegistration = true
	settings.RequireRegistrationSecret = false
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	session := uuid.New()
	f.exec(`INSERT INTO registration_sessions (id, email, email_verified_at, secret_validated, expires_at) VALUES ($1, 'selfreg@example.test', $2, TRUE, $3)`,
		session, time.Now(), time.Now().Add(time.Hour))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE email = 'selfreg@example.test'`) })

	body := fmt.Sprintf(`{"session_id":%q,"first_name":"Ada","last_name":"Lovelace","password":"long enough"}`, session)
	recorder := f.do(t, http.MethodPost, "/api/auth/registration/complete", body, "", false)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("registration answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Token == "" || payload.RefreshToken == "" {
		t.Fatalf("a self-registered session lapses after one day without a refresh token: %s", recorder.Body.String())
	}
}

// Verification links are guessable only by trying, so the link endpoint counts attempts like the other registration steps
func TestRegistrationLinkAttemptsAreLimited(t *testing.T) {
	f := newAuthzFixture(t)
	loginLimiter.mu.Lock()
	loginLimiter.buckets = map[string]*rateBucket{}
	loginLimiter.mu.Unlock()
	t.Cleanup(func() {
		loginLimiter.mu.Lock()
		loginLimiter.buckets = map[string]*rateBucket{}
		loginLimiter.mu.Unlock()
	})
	var last string
	for range 12 {
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/auth/registration/verify?token=guess", nil))
		last = recorder.Header().Get("Location")
	}
	if !strings.Contains(last, "error=too_many_attempts") {
		t.Errorf("the twelfth guess redirected to %q, want the too-many-attempts error", last)
	}
}

// Opens self-registration behind a secret and returns one unused secret
func (f *authzFixture) requireRegistrationSecret(t *testing.T) string {
	t.Helper()
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	f.enableMail(t)
	settings := f.server.currentServerSettings()
	settings.AllowSelfRegistration = true
	settings.RequireRegistrationSecret = true
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	row, err := f.server.generateRegistrationSecret()
	if err != nil {
		t.Fatal(err)
	}
	return row.Secret
}

func (f *authzFixture) registrationStep(t *testing.T, step, body string) (int, map[string]any) {
	t.Helper()
	recorder := f.do(t, http.MethodPost, "/api/auth/registration/"+step, body, "", false)
	var payload map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
	return recorder.Code, payload
}

func (f *authzFixture) registrationSession(t *testing.T, secret string) string {
	t.Helper()
	code, payload := f.registrationStep(t, "validate-secret", fmt.Sprintf(`{"secret":%q}`, secret))
	session, _ := payload["session_id"].(string)
	if code != http.StatusOK || session == "" {
		t.Fatalf("the secret answered %d %v", code, payload)
	}
	return session
}

func TestOneRegistrationSecretCreatesOneAccount(t *testing.T) {
	f := newAuthzFixture(t)
	secret := f.requireRegistrationSecret(t)
	sessions := []string{f.registrationSession(t, secret), f.registrationSession(t, secret)}
	for i, session := range sessions {
		f.exec(`UPDATE registration_sessions SET email = $2, email_verified_at = $3 WHERE id = $1`,
			session, fmt.Sprintf("secret-%d@example.test", i), time.Now())
	}
	complete := `{"session_id":%q,"first_name":"Ada","last_name":"Lovelace","password":"long enough"}`
	if code, payload := f.registrationStep(t, "complete", fmt.Sprintf(complete, sessions[0])); code != http.StatusCreated {
		t.Fatalf("the first account answered %d %v", code, payload)
	}
	code, payload := f.registrationStep(t, "complete", fmt.Sprintf(complete, sessions[1]))
	if code != http.StatusUnauthorized || payload["code"] != ErrInvalidSecret {
		t.Errorf("a spent secret answered %d %v, want 401 with %s", code, payload, ErrInvalidSecret)
	}
	var accounts int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email LIKE 'secret-%@example.test'`).Scan(&accounts); err != nil || accounts != 1 {
		t.Errorf("one secret opened %d accounts, error %v", accounts, err)
	}
}

func TestAnotherAddressNeedsItsOwnVerification(t *testing.T) {
	f := newAuthzFixture(t)
	session := f.registrationSession(t, f.requireRegistrationSecret(t))
	start := func(address string) {
		t.Helper()
		if code, payload := f.registrationStep(t, "start", fmt.Sprintf(`{"session_id":%q,"email":%q}`, session, address)); code != http.StatusOK {
			t.Fatalf("start for %s answered %d %v", address, code, payload)
		}
	}
	follow := func(address string) string {
		t.Helper()
		_, text := f.lastMail(t, address)
		link := regexp.MustCompile(`/auth/registration/verify\?token=[A-Za-z0-9_-]+`).FindString(text)
		if link == "" {
			t.Fatalf("no verification link in the mail:\n%s", text)
		}
		return f.do(t, http.MethodGet, "/api"+link, "", "", false).Header().Get("Location")
	}
	start("mine@example.test")
	if target := follow("mine@example.test"); !strings.Contains(target, "verified=1") {
		t.Fatalf("the link of the pending address led to %q", target)
	}
	start("someone-else@example.test")
	if target := follow("mine@example.test"); !strings.Contains(target, "error=invalid_token") {
		t.Errorf("the link of the replaced address led to %q", target)
	}
	code, payload := f.registrationStep(t, "complete",
		fmt.Sprintf(`{"session_id":%q,"first_name":"Ada","last_name":"Lovelace","password":"long enough"}`, session))
	if code != http.StatusUnauthorized || payload["code"] != ErrSessionExpired {
		t.Errorf("an address nobody verified answered %d %v, want 401 with %s", code, payload, ErrSessionExpired)
	}
}

// The comparison takes long enough for another start to swap the address underneath it
func TestAPinVerifiesOnlyTheAddressItWasSentTo(t *testing.T) {
	f := newAuthzFixture(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("123456"), 13)
	if err != nil {
		t.Fatal(err)
	}
	session := uuid.New()
	f.exec(`INSERT INTO registration_sessions (id, email, pin_hash, secret_validated, expires_at) VALUES ($1, 'mine@example.test', $2, TRUE, $3)`,
		session, string(hash), time.Now().Add(time.Hour))
	verified := make(chan error, 1)
	go func() { verified <- f.server.verifyRegistrationSessionPIN(session, "123456") }()
	time.Sleep(60 * time.Millisecond)
	f.exec(`UPDATE registration_sessions SET email = 'someone-else@example.test', pin_hash = 'other', email_verified_at = NULL WHERE id = $1`, session)
	if err := <-verified; err == nil {
		t.Error("the PIN of one address verified another one")
	}
	var open bool
	if err := f.db.QueryRow(`SELECT email_verified_at IS NULL FROM registration_sessions WHERE id = $1`, session).Scan(&open); err != nil || !open {
		t.Errorf("the swapped address counts as verified, error %v", err)
	}
}

func TestStartingWithoutASecretNamesNoAccount(t *testing.T) {
	f := newAuthzFixture(t)
	f.requireRegistrationSecret(t)
	for _, address := range []string{"authz-" + f.viewer.String() + "@example.test", "nobody@example.test"} {
		code, payload := f.registrationStep(t, "start", fmt.Sprintf(`{"session_id":%q,"email":%q}`, uuid.NewString(), address))
		if code != http.StatusUnauthorized || payload["code"] != ErrSessionExpired {
			t.Errorf("%s answered %d %v, want 401 with %s", address, code, payload, ErrSessionExpired)
		}
	}
}

// Every guess comes from another address, which the limit per address does not see
func TestARegistrationCodeTakesFiveWrongGuesses(t *testing.T) {
	f := newAuthzFixture(t)
	code := func(pin string) string {
		hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		return string(hash)
	}
	session := uuid.New()
	f.exec(`INSERT INTO registration_sessions (id, email, pin_hash, secret_validated, expires_at) VALUES ($1, 'guess@example.test', $2, TRUE, $3)`,
		session, code("123456"), time.Now().Add(time.Hour))
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM registration_sessions WHERE id = $1`, session) })
	for n := range registrationPINFailures.max {
		if err := f.server.verifyRegistrationSessionPIN(session, fmt.Sprintf("00000%d", n)); !errors.Is(err, errRegistrationPINWrong) {
			t.Fatalf("guess %d = %v", n+1, err)
		}
	}
	if err := f.server.verifyRegistrationSessionPIN(session, "123456"); !errors.Is(err, errRegistrationSessionInvalid) {
		t.Errorf("the right code after five wrong ones = %v, want the code used up", err)
	}
	f.exec(`UPDATE registration_sessions SET pin_hash = $2 WHERE id = $1`, session, code("654321"))
	if err := f.server.verifyRegistrationSessionPIN(session, "654321"); err != nil {
		t.Errorf("the code of a second mail = %v, want it accepted", err)
	}
}
