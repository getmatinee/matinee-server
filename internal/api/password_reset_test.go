// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the reset link reaches the outbox in the account language, works once and hides which addresses exist

package api

import (
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/secret"
	"golang.org/x/crypto/bcrypt"
)

var resetLinkRe = regexp.MustCompile(`reset-password\?token=([A-Za-z0-9_-]+)`)

// Turns on outbound mail and the public web URL, without which the reset flow answers 503
func (f *authzFixture) enableMail(t *testing.T) {
	t.Helper()
	encrypted, err := secret.Seal("smtp-secret", f.server.config.JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.server.persistEmailSettings(models.EmailSettings{
		Enabled: true, SMTPHost: "smtp.example.test", SMTPPort: 587, SMTPUsername: "mailer",
		SMTPPassword: encrypted, FromEmail: "matinee@example.test",
	}); err != nil {
		t.Fatal(err)
	}
	settings := f.server.currentServerSettings()
	settings.PublicWebURL = "https://watch.example.test"
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM app_settings WHERE key IN ('email', 'server')`)
		f.server.emailSettings = settingCache[models.EmailSettings]{}
		f.server.serverSettings = settingCache[models.ServerSettings]{}
	})
}

// The newest outbox row for the recipient, as subject and text body
func (f *authzFixture) lastMail(t *testing.T, to string) (string, string) {
	t.Helper()
	var subject, text string
	err := f.db.QueryRow(`
		SELECT subject, body_text FROM email_outbox WHERE recipient = $1 ORDER BY created_at DESC LIMIT 1
	`, to).Scan(&subject, &text)
	if err != nil {
		t.Fatalf("no mail queued for %s: %v", to, err)
	}
	return subject, text
}

func (f *authzFixture) anon(t *testing.T, method, path, body string) int {
	t.Helper()
	return f.do(t, method, path, body, "", false).Code
}

func TestPasswordResetIsUnavailableWithoutMail(t *testing.T) {
	f := newAuthzFixture(t)
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset", `{"identifier":"someone"}`); code != http.StatusServiceUnavailable {
		t.Errorf("reset without mail answered %d, want 503", code)
	}
}

func TestPasswordResetLinkWorksOnceAndReadsTheAccountLanguage(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	viewerMail := "authz-" + f.viewer.String() + "@example.test"
	f.exec(`UPDATE users SET ui_language = 'de' WHERE id = $1`, f.viewer)

	for _, identifier := range []string{"nobody-here", viewerMail} {
		if code := f.anon(t, http.MethodPost, "/api/auth/password-reset", `{"identifier":"`+identifier+`"}`); code != http.StatusOK {
			t.Fatalf("reset for %q answered %d, want 200 either way", identifier, code)
		}
	}
	var queued int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM email_outbox`).Scan(&queued)
	if queued != 1 {
		t.Fatalf("%d mails queued, want one for the real account only", queued)
	}
	subject, text := f.lastMail(t, viewerMail)
	if subject != "Passwort zurücksetzen" {
		t.Errorf("subject = %q, want the German one", subject)
	}
	match := resetLinkRe.FindStringSubmatch(text)
	if match == nil {
		t.Fatalf("no reset link in the mail:\n%s", text)
	}
	token := match[1]

	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+token+`","password":"short"}`); code != http.StatusBadRequest {
		t.Errorf("a short password answered %d, want 400", code)
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+token+`","password":"new-password-1"}`); code != http.StatusOK {
		t.Fatalf("completing the reset answered %d", code)
	}
	var hash string
	_ = f.db.QueryRow(`SELECT password_hash FROM users WHERE id = $1`, f.viewer).Scan(&hash)
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("new-password-1")) != nil {
		t.Error("the new password was not stored")
	}
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+token+`","password":"new-password-2"}`); code != http.StatusUnauthorized {
		t.Errorf("a used link answered %d, want 401", code)
	}
}

func TestExpiredResetLinkIsRefused(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	link, err := f.server.issuePasswordLink(f.viewer, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	token := resetLinkRe.FindStringSubmatch(link)[1]
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+token+`","password":"new-password-1"}`); code != http.StatusUnauthorized {
		t.Errorf("an expired link answered %d, want 401", code)
	}
}

func TestNewerResetLinkReplacesTheOlder(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	first, _ := f.server.issuePasswordLink(f.viewer, time.Hour)
	if _, err := f.server.issuePasswordLink(f.viewer, time.Hour); err != nil {
		t.Fatal(err)
	}
	token := resetLinkRe.FindStringSubmatch(first)[1]
	if code := f.anon(t, http.MethodPost, "/api/auth/password-reset/complete", `{"token":"`+token+`","password":"new-password-1"}`); code != http.StatusUnauthorized {
		t.Errorf("the replaced link answered %d, want 401", code)
	}
	var open int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM password_resets WHERE user_id = $1 AND used_at IS NULL`, f.viewer).Scan(&open)
	if open != 1 {
		t.Errorf("%d open links, want 1", open)
	}
}
