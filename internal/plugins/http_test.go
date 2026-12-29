// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the inbound plugin HTTP hook and OAuth-callback dispatch

package plugins

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// db stays nil, so the script must touch neither storage nor playlists
func loadTestPlugin(t *testing.T, script string) *Instance {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	m := testManager(t)
	inst, err := newInstance(m, dir, Manifest{ID: "test", Name: "Test", Version: "1.0.0", Main: "main.js"}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(inst.close)
	m.instances["test"] = inst
	return inst
}

func TestDispatchHookRoundTrip(t *testing.T) {
	inst := loadTestPlugin(t, `
		matinee.http.onRequest('echo', function (req) {
			return {
				status: 201,
				body: JSON.stringify({ method: req.method, q: req.query.a, base: req.baseUrl }),
				contentType: 'application/json',
			}
		})
		matinee.http.onRequest('redir', function () {
			return { redirect: 'https://example.com/next' }
		})
	`)

	resp, err := inst.dispatchHook("echo", HookRequest{
		Method:  "POST",
		Query:   map[string]string{"a": "1"},
		BaseURL: "https://host/api",
	})
	if err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}
	if resp.Status != 201 || resp.ContentType != "application/json" {
		t.Fatalf("unexpected response meta: %+v", resp)
	}
	want := `{"method":"POST","q":"1","base":"https://host/api"}`
	if resp.Body != want {
		t.Fatalf("body = %s, want %s", resp.Body, want)
	}

	resp, err = inst.dispatchHook("redir", HookRequest{Method: "GET"})
	if err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}
	if resp.Redirect != "https://example.com/next" {
		t.Fatalf("redirect = %q", resp.Redirect)
	}
}

func TestDispatchHookNotFound(t *testing.T) {
	inst := loadTestPlugin(t, `matinee.log('no hooks')`)
	if _, err := inst.dispatchHook("missing", HookRequest{}); !errors.Is(err, ErrHookNotFound) {
		t.Fatalf("err = %v, want ErrHookNotFound", err)
	}
	if _, err := inst.dispatchCallback(HookRequest{}); !errors.Is(err, ErrHookNotFound) {
		t.Fatalf("callback err = %v, want ErrHookNotFound", err)
	}
}

func TestDispatchCallback(t *testing.T) {
	inst := loadTestPlugin(t, `
		matinee.http.onCallback(function (req) {
			if (req.query.state !== 'good') return { redirect: (req.webUrl || '') + '/error' }
			return { redirect: (req.webUrl || '') + '/ok' }
		})
	`)
	resp, err := inst.dispatchCallback(HookRequest{Query: map[string]string{"state": "good"}, WebURL: "https://web"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Redirect != "https://web/ok" {
		t.Fatalf("redirect = %q", resp.Redirect)
	}
	resp, _ = inst.dispatchCallback(HookRequest{Query: map[string]string{"state": "bad"}, WebURL: "https://web"})
	if resp.Redirect != "https://web/error" {
		t.Fatalf("redirect = %q", resp.Redirect)
	}
}

func TestManagerDispatchUnknownPlugin(t *testing.T) {
	m := testManager(t)
	if _, err := m.DispatchHook("nope", "x", HookRequest{}); !errors.Is(err, ErrPluginNotRunning) {
		t.Fatalf("err = %v, want ErrPluginNotRunning", err)
	}
}

// Plugin redirects land in the Matinee origin, so only web schemes and paths may pass
func TestPluginRedirectsStayOnTheWeb(t *testing.T) {
	for target, safe := range map[string]bool{
		"https://accounts.example.com/authorize": true,
		"http://192.168.1.10/settings/plugins":   true,
		"/settings/plugins?connected=1":          true,
		"javascript:alert(document.cookie)":      false,
		"JaVaScRiPt:alert(1)":                    false,
		" javascript:alert(1)":                   false,
		"\tjavascript:alert(1)":                  false,
		"data:text/html,<script>x()</script>":    false,
		"vbscript:msgbox(1)":                     false,
	} {
		if got := SafeRedirect(target); got != safe {
			t.Errorf("SafeRedirect(%q) = %v, want %v", target, got, safe)
		}
	}

	inst := loadTestPlugin(t, `matinee.http.onCallback(function () { return { redirect: "javascript:alert(1)" } })`)
	if _, err := inst.dispatchCallback(HookRequest{}); err == nil {
		t.Error("a callback redirecting to javascript: was passed through")
	}
}

// Callbacks see their own cookies and may set new ones, within what the browser and the header can carry
func TestCallbackCookiesRoundTrip(t *testing.T) {
	inst := loadTestPlugin(t, `matinee.http.onCallback(function (req) {
		if (req.query.bad) return { cookies: [{ name: 'with space', value: 'x' }] }
		return { redirect: '/login', cookies: [{ name: 'state', value: 'seen-' + req.cookies.state, maxAge: 600 }] }
	})`)
	resp, err := inst.dispatchCallback(HookRequest{Cookies: map[string]string{"state": "abc"}, Query: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Cookies) != 1 || resp.Cookies[0].Name != "state" || resp.Cookies[0].Value != "seen-abc" || resp.Cookies[0].MaxAge != 600 {
		t.Errorf("cookies = %+v, want the state cookie built from the request cookie", resp.Cookies)
	}
	if _, err := inst.dispatchCallback(HookRequest{Query: map[string]string{"bad": "1"}}); err == nil {
		t.Error("a cookie name with a space was accepted")
	}
}
