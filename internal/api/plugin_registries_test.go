// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests around the built-in official plugin registry

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/google/uuid"
)

func (f *authzFixture) registryName(t *testing.T, id uuid.UUID) (string, bool) {
	t.Helper()
	var name string
	err := f.db.QueryRow(`SELECT name FROM plugin_registries WHERE id = $1`, id).Scan(&name)
	if err != nil {
		return "", false
	}
	return name, true
}

func (f *authzFixture) storedPluginsChannel(t *testing.T) (string, bool) {
	t.Helper()
	var channel string
	err := f.db.QueryRow(`SELECT value->>'channel' FROM app_settings WHERE key = 'plugins'`).Scan(&channel)
	if err != nil {
		return "", false
	}
	return channel, true
}

func TestCatalogChannelRoundTripsThroughTheNewEndpoint(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`DELETE FROM app_settings WHERE key = 'plugins'`)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'plugins'`) })

	if got := f.server.registryChannel(plugins.DefaultRegistryURL); got != plugins.ChannelStable {
		t.Errorf("the stock registry reads %q on a fresh instance, want stable by default", got)
	}
	sources := plugins.CatalogSources(nil, f.server.currentPluginsSettings().Channel)
	if len(sources) == 0 || sources[0].URL != plugins.DefaultRegistryURL {
		t.Errorf("the catalog sources lack the built-in registry: %v", sources)
	}

	recorder := f.do(t, http.MethodPatch, "/api/admin/plugins/catalog", `{"channel":"nightly"}`, f.adminToken, false)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("an unknown channel answered %d, want %d: %s",
			recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}

	recorder = f.do(t, http.MethodPatch, "/api/admin/plugins/catalog", `{"channel":"development"}`, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("switching to development answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if channel, ok := f.storedPluginsChannel(t); !ok || channel != plugins.ChannelDevelopment {
		t.Errorf("persisted channel = %q, present %v, want development", channel, ok)
	}
	if got := f.server.registryChannel(plugins.DefaultRegistryURL); got != plugins.ChannelDevelopment {
		t.Errorf("the stock registry reads %q after the switch, want development", got)
	}
	if got := f.server.registryChannel("https://example.test/registry.json"); got != plugins.ChannelStable {
		t.Errorf("a custom registry reads %q, want stable regardless of the setting", got)
	}

	recorder = f.do(t, http.MethodPatch, "/api/admin/plugins/catalog", `{"channel":"stable"}`, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("switching back to stable answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if got := f.server.registryChannel(plugins.DefaultRegistryURL); got != plugins.ChannelStable {
		t.Errorf("the stock registry reads %q after switching back, want stable", got)
	}
}

// Accepting the stock URL would materialize a row for the built-in registry, and the error text pins the refusal before any fetch
func TestOfficialRegistryURLIsRefused(t *testing.T) {
	f := newAuthzFixture(t)

	recorder := f.do(t, http.MethodPost, "/api/admin/plugins/registries",
		`{"url":"`+plugins.DefaultRegistryURL+`"}`, f.adminToken, false)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("adding the official registry answered %d, want %d: %s",
			recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "already configured") {
		t.Errorf("the refusal does not name the reason: %s", recorder.Body.String())
	}
	var stockRows int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM plugin_registries WHERE url = $1`,
		plugins.DefaultRegistryURL).Scan(&stockRows); err != nil || stockRows != 0 {
		t.Errorf("stock rows after the refused add: %d, err %v, want none", stockRows, err)
	}
}

func TestCustomRegistriesStayDeletable(t *testing.T) {
	f := newAuthzFixture(t)
	id := uuid.New()
	f.exec(`INSERT INTO plugin_registries (id, url, name) VALUES ($1, $2, 'Custom')`,
		id, "https://example.test/registry-"+id.String()+".json")
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM plugin_registries WHERE id = $1`, id) })

	recorder := f.do(t, http.MethodDelete, "/api/admin/plugins/registries/"+id.String(), "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("deleting a custom registry answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if _, ok := f.registryName(t, id); ok {
		t.Error("the custom registry row survived its deletion")
	}
}
