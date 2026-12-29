// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Every template renders the link and text the reader needs in the recipient's language, with both bodies in the MIME envelope

package email

import (
	"strings"
	"testing"
)

const verifyLink = "https://matinee.example.test/verify?token=abc123&user=42"

func TestRegistrationVerificationCarriesPinAndLink(t *testing.T) {
	msg := RegistrationVerification("en", "Matinee <Home>", "483920", verifyLink)
	if msg.Subject == "" {
		t.Error("the verification email has no subject")
	}
	if !strings.Contains(msg.Text, "483920") || !strings.Contains(msg.Text, verifyLink) {
		t.Errorf("the text body lacks the pin or the link:\n%s", msg.Text)
	}
	if !strings.Contains(msg.HTML, "483920") || !strings.Contains(msg.HTML, `href="https://matinee.example.test/verify?token=abc123&amp;user=42"`) {
		t.Errorf("the HTML body lacks the pin or the escaped link:\n%s", msg.HTML)
	}
	if strings.Contains(msg.HTML, "Matinee <Home>") || !strings.Contains(msg.HTML, "Matinee &lt;Home&gt;") {
		t.Error("the product name reached the HTML unescaped")
	}
}

// Languages the catalog does not carry fall back to English instead of an empty subject
func TestTemplatesFollowTheRecipientLanguage(t *testing.T) {
	cases := []struct {
		name    string
		lang    string
		subject string
		footer  string
	}{
		{"german reads german", "de", "Passwort zurücksetzen", "Gesendet von Matinee."},
		{"french reads french", "fr", "Réinitialise ton mot de passe", "Envoyé par Matinee."},
		{"unknown falls back to english", "pt", "Reset your password", "Sent by Matinee."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := PasswordReset(tc.lang, "Matinee", verifyLink)
			if msg.Subject != tc.subject {
				t.Errorf("subject = %q, want %q", msg.Subject, tc.subject)
			}
			if !strings.Contains(msg.HTML, tc.footer) {
				t.Errorf("the footer is not in the recipient language:\n%s", msg.HTML)
			}
			if !strings.Contains(msg.Text, verifyLink) || !strings.Contains(msg.HTML, `href="https://matinee.example.test/verify?token=abc123&amp;user=42"`) {
				t.Error("the reset link is missing from a body")
			}
		})
	}
}

func TestPickLanguagePrefersTheFirstSupported(t *testing.T) {
	cases := []struct {
		name       string
		candidates []string
		want       string
	}{
		{"account language wins", []string{"it", "de"}, "it"},
		{"empty account falls to the server default", []string{"", "de"}, "de"},
		{"nothing supported ends in english", []string{"", "pt"}, "en"},
		{"a catalog id counts by its language", []string{"de_DE", "fr"}, "de"},
		{"a region without its own mail wording still gets its language", []string{"de_CH"}, "de"},
		{"an unknown catalog id falls to the server default", []string{"pt_BR", "it_IT"}, "it"},
	}
	for _, tc := range cases {
		if got := PickLanguage(tc.candidates...); got != tc.want {
			t.Errorf("%s: PickLanguage(%v) = %q, want %q", tc.name, tc.candidates, got, tc.want)
		}
	}
}

func TestWelcomeNamesTheUsername(t *testing.T) {
	msg := Welcome("es", "Matinee", "anna.meier", verifyLink)
	for _, body := range []string{msg.Text, msg.HTML} {
		if !strings.Contains(body, "anna.meier") {
			t.Errorf("the welcome mail does not name the account:\n%s", body)
		}
	}
	if !strings.Contains(msg.HTML, "Elegir mi contraseña") {
		t.Error("the link label is not Spanish")
	}
}

func TestEveryLanguageCarriesEveryKey(t *testing.T) {
	for lang, strings := range catalog {
		for key := range catalog["en"] {
			if _, ok := strings[key]; !ok {
				t.Errorf("%s lacks %q", lang, key)
			}
		}
		if len(strings) != len(catalog["en"]) {
			t.Errorf("%s carries %d keys, english has %d", lang, len(strings), len(catalog["en"]))
		}
	}
}

func TestBuildMessageCarriesBothBodies(t *testing.T) {
	msg := RegistrationVerification("en", "Matinee", "483920", verifyLink)
	raw := string(buildMessage("Matinee", "noreply@example.test", "user@example.test", msg.Subject, msg.Text, msg.HTML, "bnd"))
	for _, want := range []string{
		"From: Matinee <noreply@example.test>",
		"To: user@example.test",
		"Subject: Verify your email",
		"Content-Type: multipart/alternative; boundary=bnd",
		"Content-Type: text/plain; charset=UTF-8",
		"Content-Type: text/html; charset=UTF-8",
		qpEncode(msg.Text),
		qpEncode(msg.HTML),
		"--bnd--",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("the message lacks %q", want)
		}
	}

	plain := string(buildMessage("Matinee", "noreply@example.test", "user@example.test", "Hi", "text only", "", "bnd"))
	if strings.Contains(plain, "multipart") || !strings.Contains(plain, "text only") {
		t.Errorf("a text-only message must not be multipart:\n%s", plain)
	}
}
