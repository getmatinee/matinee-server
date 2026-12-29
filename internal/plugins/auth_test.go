// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the sign-in provider host API, its verdicts, scope gate, tickets and teardown

package plugins

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loadAuthTestPlugin(t *testing.T, id string, script string, scopes ...string) *Instance {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	m := testManager(t)
	inst, err := newInstance(m, dir, Manifest{ID: id, Name: "Auth test", Version: "1.0.0", Main: "main.js", Scopes: scopes}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(inst.close)
	return inst
}

func TestAuthenticateVerdictsReachTheProvider(t *testing.T) {
	inst := loadAuthTestPlugin(t, "auth-verdicts", `
		matinee.auth.registerProvider({
			name: 'Fake LDAP',
			authenticate: function (username, password) {
				if (username === 'nobody') return null
				if (password !== 'secret') return false
				if (username === 'broken') return { username: 'broken' }
				if (username === 'crash') throw new Error('directory exploded')
				return { id: 'guid-' + username, username: username, email: username + '@example.test', admin: username === 'boss' }
			},
		})
	`, "auth")
	defer inst.close()

	provider, ok := PasswordAuthProvider()
	if !ok || provider.PluginID != "auth-verdicts" || provider.Name != "Fake LDAP" || provider.Redirect {
		t.Fatalf("provider not registered as expected: %+v", provider)
	}
	if _, err := provider.Authenticate("nobody", "secret"); !errors.Is(err, ErrAuthUnknownUser) {
		t.Errorf("null answered %v, want ErrAuthUnknownUser", err)
	}
	if _, err := provider.Authenticate("anna", "wrong"); !errors.Is(err, ErrAuthRejected) {
		t.Errorf("false answered %v, want ErrAuthRejected", err)
	}
	if _, err := provider.Authenticate("broken", "secret"); err == nil || errors.Is(err, ErrAuthRejected) || errors.Is(err, ErrAuthUnknownUser) {
		t.Errorf("an identity without id answered %v, want a provider error", err)
	}
	if _, err := provider.Authenticate("crash", "secret"); err == nil || errors.Is(err, ErrAuthRejected) || errors.Is(err, ErrAuthUnknownUser) {
		t.Errorf("a throw answered %v, want a provider error", err)
	}
	identity, err := provider.Authenticate("boss", "secret")
	if err != nil {
		t.Fatalf("valid credentials answered %v", err)
	}
	if identity.ID != "guid-boss" || identity.Email != "boss@example.test" || identity.Admin == nil || !*identity.Admin {
		t.Errorf("identity = %+v", identity)
	}

	inst.close()
	if _, ok := PasswordAuthProvider(); ok {
		t.Error("the provider survived the plugin unload")
	}
}

func TestAuthAPIRequiresTheScope(t *testing.T) {
	inst := loadAuthTestPlugin(t, "auth-scope", `
		if (typeof matinee.auth !== 'undefined') throw new Error('auth surface present without the scope')
		if (typeof matinee.ldap !== 'undefined') throw new Error('ldap surface present without the scope')
	`)
	defer inst.close()
	if SSOActive() {
		t.Error("a plugin without the scope activated single sign-on")
	}
}

func TestRedirectProviderTicketsRoundTrip(t *testing.T) {
	inst := loadAuthTestPlugin(t, "auth-redirect", `
		matinee.auth.registerProvider({ name: 'Fake IdP', redirect: true })
		matinee.http.onCallback(function (req) {
			var ticket = matinee.auth.issueTicket({ id: 'sub-1', username: 'anna', email: 'anna@example.test' })
			return { redirect: req.webUrl + '/login?sso_ticket=' + ticket }
		})
	`, "auth")
	defer inst.close()

	redirects := RedirectAuthProviders()
	if len(redirects) != 1 || redirects[0].Name != "Fake IdP" || !redirects[0].Redirect {
		t.Fatalf("redirect providers = %+v", redirects)
	}
	resp, err := inst.dispatchCallback(HookRequest{Method: "GET", WebURL: "https://watch.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "https://watch.example.test/login?sso_ticket="
	if len(resp.Redirect) <= len(prefix) || resp.Redirect[:len(prefix)] != prefix {
		t.Fatalf("redirect = %q", resp.Redirect)
	}
	ticket := resp.Redirect[len(prefix):]
	providerID, identity, ok := ClaimAuthTicket(ticket, "")
	if !ok || providerID != "auth-redirect" || identity.ID != "sub-1" || identity.Username != "anna" {
		t.Fatalf("claim = %q %+v %v", providerID, identity, ok)
	}
	if _, _, ok := ClaimAuthTicket(ticket, ""); ok {
		t.Error("a ticket in an exchange was claimed a second time")
	}
	ReleaseAuthTicket(ticket, false)
	if _, _, ok := ClaimAuthTicket(ticket, ""); !ok {
		t.Error("a ticket released for a second factor cannot be claimed again")
	}
	ReleaseAuthTicket(ticket, true)
	if _, _, ok := ClaimAuthTicket(ticket, ""); ok {
		t.Error("a spent ticket is still valid")
	}

	authMu.Lock()
	authTickets["stale"] = authTicket{providerID: "auth-redirect", identity: Identity{ID: "x", Username: "x"}, expires: time.Now().Add(-time.Second)}
	authMu.Unlock()
	if _, _, ok := ClaimAuthTicket("stale", ""); ok {
		t.Error("an expired ticket is still valid")
	}
}

func TestLDAPAttributeTextKeepsBinaryIDsStable(t *testing.T) {
	if got := ldapAttributeText([]byte("anna")); got != "anna" {
		t.Errorf("text value rendered as %q", got)
	}
	guid := []byte{0xff, 0xfe, 0x01, 0x02}
	if got := ldapAttributeText(guid); got != "fffe0102" || got != ldapAttributeText(guid) {
		t.Errorf("binary value rendered as %q", got)
	}
}

func TestBoundTicketNeedsTheVerifierOfTheAppThatStarted(t *testing.T) {
	const verifier = "an-app-secret-of-at-least-forty-three-characters"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	ticket := IssueAuthTicket("auth-redirect", Identity{ID: "sub-1", Username: "anna"})
	if !BindAuthTicket(ticket, challenge) {
		t.Fatal("a fresh ticket could not be bound")
	}
	if BindAuthTicket(ticket, "another-challenge") {
		t.Error("a bound ticket was bound a second time")
	}
	for _, wrong := range []string{"", "some-other-secret", challenge} {
		if _, _, ok := ClaimAuthTicket(ticket, wrong); ok {
			t.Fatalf("a bound ticket was claimed with verifier %q", wrong)
		}
	}
	if _, _, ok := ClaimAuthTicket(ticket, verifier); !ok {
		t.Error("a bound ticket refused its own verifier")
	}
	ReleaseAuthTicket(ticket, true)
	if BindAuthTicket("unknown", challenge) {
		t.Error("an unknown ticket was bound")
	}
}
