// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that an installed plugin reaches the settings page

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/plugins"
)

// Configs stored as text, which the schema default writes on SQLite, must come back instead of failing the scan
func TestInstalledPluginsListIncludesStoredRows(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.plugins = plugins.NewManager(plugins.Deps{DB: f.db, Dir: t.TempDir(), Secret: f.server.config.JWTSecret})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.server.plugins.Shutdown(ctx); err != nil {
			t.Errorf("plugin shutdown: %v", err)
		}
	})

	// Written the way installPlugin writes it, leaving config to the default
	f.exec(`INSERT INTO plugins (plugin_id, name, version, registry_url, enabled, manifest, updated_at)
		VALUES ($1, $2, $3, $4, TRUE, $5, NOW())`,
		"list-probe", "List Probe", "1.0.0", "https://example.test/registry.json",
		`{"id":"list-probe","name":"List Probe","version":"1.0.0"}`)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM plugins WHERE plugin_id = $1`, "list-probe") })

	recorder := f.do(t, http.MethodGet, "/api/admin/plugins", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("listing answered %d: %s", recorder.Code, recorder.Body.String())
	}

	var body struct {
		Plugins []struct {
			PluginID string          `json:"plugin_id"`
			Name     string          `json:"name"`
			Manifest json.RawMessage `json:"manifest"`
			Config   json.RawMessage `json:"config"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(body.Plugins) != 1 || body.Plugins[0].PluginID != "list-probe" {
		t.Fatalf("the installed plugin is missing from the listing: %s", recorder.Body.String())
	}
	if !json.Valid(body.Plugins[0].Manifest) || !json.Valid(body.Plugins[0].Config) {
		t.Errorf("manifest or config is not valid JSON: %s", recorder.Body.String())
	}
	if !strings.Contains(string(body.Plugins[0].Manifest), "List Probe") {
		t.Errorf("the manifest lost its content: %s", body.Plugins[0].Manifest)
	}
}
