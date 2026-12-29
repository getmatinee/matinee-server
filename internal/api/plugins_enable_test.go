// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that disabling a plugin stops the instance before the row says it is off

package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/plugins"
)

func seedLoadedPlugin(t *testing.T, f *authzFixture, dir string) string {
	t.Helper()
	const pluginID = "order-probe"
	pluginDir := filepath.Join(dir, pluginID)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"order-probe","name":"Order Probe","version":"1.0.0","main":"main.js"}`
	if err := os.WriteFile(filepath.Join(pluginDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "main.js"), []byte("var ready = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO plugins (plugin_id, name, version, registry_url, enabled, manifest, updated_at)
		VALUES ($1, 'Order Probe', '1.0.0', 'https://example.test/registry.json', TRUE, $2, NOW())`, pluginID, manifest)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM plugins WHERE plugin_id = $1`, pluginID) })
	if err := f.server.plugins.Load(pluginID); err != nil {
		t.Fatalf("load plugin: %v", err)
	}
	return pluginID
}

func TestDisableStopsThePluginBeforeItPersistsTheFlag(t *testing.T) {
	f := newAuthzFixture(t)
	dir := t.TempDir()
	f.server.plugins = plugins.NewManager(plugins.Deps{DB: f.db, Dir: dir, Secret: f.server.config.JWTSecret})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.server.plugins.Shutdown(ctx); err != nil {
			t.Errorf("plugin shutdown: %v", err)
		}
	})
	pluginID := seedLoadedPlugin(t, f, dir)
	if state := f.server.plugins.StatusFor(pluginID).State; state != "running" {
		t.Fatalf("plugin state before disabling = %q, want running", state)
	}

	restore := dbtest.FailWrites(t, f.db, "plugins", "UPDATE")
	recorder := f.do(t, http.MethodPost, "/api/admin/plugins/"+pluginID+"/disable", "", f.adminToken, false)
	restore()
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("disable with a failing write answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if state := f.server.plugins.StatusFor(pluginID).State; state == "running" {
		t.Error("the plugin kept running while the handler tried to write the disabled flag")
	}
	var enabled bool
	if err := f.db.QueryRow(`SELECT enabled FROM plugins WHERE plugin_id = $1`, pluginID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Error("a write that failed still left the row disabled")
	}
}
