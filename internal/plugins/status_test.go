// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a plugin failing to start reports as failed rather than as switched off

package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dop251/goja"

	"github.com/getmatinee/matinee-server/internal/product"
)

func writePlugin(t *testing.T, m *Manager, id, manifest string) {
	t.Helper()
	dir := filepath.Join(m.deps.Dir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// Load failures have no instance to hold the error and must still surface, or the row looks untouched with a working Disable button
func TestStatusForReportsAPluginThatFailedToLoad(t *testing.T) {
	m := testManager(t)
	writePlugin(t, m, "too-new", `{
		"id": "too-new",
		"name": "Too New",
		"version": "1.0.0",
		"main": "main.js",
		"matinee_min": "999.0.0"
	}`)

	if err := m.Load("too-new"); err == nil {
		t.Fatalf("expected a load error for a plugin requiring Matinee 999.0.0, server is %s", product.Version)
	}

	status := m.StatusFor("too-new")
	if status.State != "error" {
		t.Errorf("state = %q, want error", status.State)
	}
	if status.LastError == "" {
		t.Error("an error state with no reason tells the admin nothing")
	}
}

func TestStatusForReportsDisabledWhenNothingFailed(t *testing.T) {
	m := testManager(t)
	if state := m.StatusFor("never-loaded").State; state != "disabled" {
		t.Errorf("state = %q, want disabled", state)
	}
}

func TestLoadReplacesAPreviousFailure(t *testing.T) {
	m := testManager(t)
	writePlugin(t, m, "flaky", `{"id":"flaky","name":"Flaky","version":"1.0.0","main":"main.js","matinee_min":"999.0.0"}`)
	if err := m.Load("flaky"); err == nil {
		t.Fatal("expected the first load to fail")
	}

	writePlugin(t, m, "flaky", `{"id":"flaky","name":"Flaky","version":"1.0.0","main":"main.js","matinee_min":"998.0.0"}`)
	if err := m.Load("flaky"); err == nil {
		t.Fatal("expected the second load to fail")
	}

	last := m.StatusFor("flaky").LastError
	if !strings.Contains(last, "998") {
		t.Errorf("last error = %q, want the reason from the most recent load", last)
	}
}

// Without a scope of their own, any installed plugin could answer lookups or take over filename parsing
func TestExtensionAPIsRequireTheirScope(t *testing.T) {
	cases := []struct {
		scope string
		call  string
	}{
		{"metadata-providers", "registerMetadataProvider"},
		{"scanners", "registerScanner"},
	}
	for _, tc := range cases {
		t.Run(tc.call, func(t *testing.T) {
			without := &Instance{manifest: Manifest{ID: "p"}, vm: goja.New()}
			host := without.vm.NewObject()
			without.installExtensionAPI(host)
			if v := host.Get(tc.call); v != nil && !goja.IsUndefined(v) {
				t.Errorf("%s is reachable without the %q scope", tc.call, tc.scope)
			}

			with := &Instance{manifest: Manifest{ID: "p", Scopes: []string{tc.scope}}, vm: goja.New()}
			hostWith := with.vm.NewObject()
			with.installExtensionAPI(hostWith)
			if v := hostWith.Get(tc.call); v == nil || goja.IsUndefined(v) {
				t.Errorf("%s is missing even with the %q scope", tc.call, tc.scope)
			}
		})
	}
}

// Replacing the filename parser is a far wider grant than adding a metadata source
func TestExtensionScopesAreSeparate(t *testing.T) {
	i := &Instance{manifest: Manifest{ID: "p", Scopes: []string{"metadata-providers"}}, vm: goja.New()}
	host := i.vm.NewObject()
	i.installExtensionAPI(host)
	if v := host.Get("registerScanner"); v != nil && !goja.IsUndefined(v) {
		t.Error("the metadata-providers scope also granted registerScanner")
	}
}
