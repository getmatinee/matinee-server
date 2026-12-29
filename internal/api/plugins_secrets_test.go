// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that plugin password fields are masked on read and merged on write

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

const secretProbeManifest = `{"id":"secret-probe","name":"Secret Probe","version":"1.0.0","config":[` +
	`{"key":"token","label":"Token","type":"password"},{"key":"region","label":"Region","type":"text"},` +
	`{"key":"servers","label":"Servers","type":"list","fields":[{"key":"name","label":"Name"},{"key":"token","label":"Token","type":"password"}]}]}`

func pluginSecretFixture(t *testing.T) *authzFixture {
	t.Helper()
	f := newAuthzFixture(t)
	f.server.plugins = plugins.NewManager(plugins.Deps{DB: f.db, Dir: t.TempDir(), Secret: f.server.config.JWTSecret})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.server.plugins.Shutdown(ctx); err != nil {
			t.Errorf("plugin shutdown: %v", err)
		}
	})
	f.exec(`INSERT INTO plugins (plugin_id, name, version, registry_url, enabled, manifest, config, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, $5, $6, NOW())`,
		"secret-probe", "Secret Probe", "1.0.0", "https://example.test/registry.json",
		secretProbeManifest, `{"token":"stored-token","region":"eu"}`)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM plugins WHERE plugin_id = $1`, "secret-probe") })
	return f
}

func (f *authzFixture) storedPluginConfig(t *testing.T) map[string]any {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRow(`SELECT config FROM plugins WHERE plugin_id = $1`, "secret-probe").Scan(&raw); err != nil {
		t.Fatalf("load plugin config: %v", err)
	}
	if strings.Contains(string(raw), "token\":\"stored-token") || strings.Contains(string(raw), "fresh-token") {
		t.Errorf("a password is readable in the database: %s", raw)
	}
	return f.server.plugins.OpenConfig(pluginConfigFields([]byte(secretProbeManifest)), raw)
}

func TestInstalledPluginsListMasksPasswordFields(t *testing.T) {
	f := pluginSecretFixture(t)
	recorder := f.do(t, http.MethodGet, "/api/admin/plugins", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("listing answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "stored-token") {
		t.Fatalf("a clear-text password reached the listing: %s", recorder.Body.String())
	}
	var body struct {
		Plugins []struct {
			Config map[string]any `json:"config"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(body.Plugins) != 1 {
		t.Fatalf("expected one plugin: %s", recorder.Body.String())
	}
	if got := body.Plugins[0].Config["token"]; got != secretMask {
		t.Errorf("token = %v, want the mask", got)
	}
	if got := body.Plugins[0].Config["region"]; got != "eu" {
		t.Errorf("a text field was changed: %v", got)
	}
}

func TestPluginConfigPasswordWritesFollowTheContract(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		token string
	}{
		{"an absent field keeps the password", `{"region":"us"}`, "stored-token"},
		{"the read mask keeps the password", `{"region":"us","token":"********"}`, "stored-token"},
		{"an empty string keeps the password", `{"region":"us","token":""}`, "stored-token"},
		{"a null clears the password", `{"region":"us","token":null}`, ""},
		{"a new value replaces the password", `{"region":"us","token":"fresh-token"}`, "fresh-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := pluginSecretFixture(t)
			recorder := f.do(t, http.MethodPut, "/api/admin/plugins/secret-probe/config", tc.body, f.adminToken, false)
			if recorder.Code != http.StatusOK {
				t.Fatalf("config update answered %d: %s", recorder.Code, recorder.Body.String())
			}
			stored := f.storedPluginConfig(t)
			token, _ := stored["token"].(string)
			if token != tc.token {
				t.Errorf("stored token = %q, want %q", token, tc.token)
			}
			if stored["region"] != "us" {
				t.Errorf("the text field did not take the submitted value: %v", stored["region"])
			}
		})
	}
}

// Settings autosave one field at a time, so an update must not drop the fields it leaves out
func TestPluginConfigUpdateIsPartial(t *testing.T) {
	f := pluginSecretFixture(t)
	recorder := f.do(t, http.MethodPut, "/api/admin/plugins/secret-probe/config", `{"mode":"fast"}`, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("config update answered %d: %s", recorder.Code, recorder.Body.String())
	}
	stored := f.storedPluginConfig(t)
	if stored["region"] != "eu" || stored["token"] != "stored-token" || stored["mode"] != "fast" {
		t.Errorf("a one-key update changed the other keys: %v", stored)
	}

	recorder = f.do(t, http.MethodPut, "/api/admin/plugins/secret-probe/config", `{"region":null}`, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("config update answered %d: %s", recorder.Code, recorder.Body.String())
	}
	stored = f.storedPluginConfig(t)
	if _, kept := stored["region"]; kept {
		t.Errorf("a null did not remove the text field: %v", stored)
	}
	if stored["mode"] != "fast" || stored["token"] != "stored-token" {
		t.Errorf("removing one key changed the others: %v", stored)
	}

	recorder = f.do(t, http.MethodPut, "/api/admin/plugins/missing-plugin/config", `{}`, f.adminToken, false)
	if recorder.Code != http.StatusNotFound {
		t.Errorf("an unknown plugin answered %d, want 404", recorder.Code)
	}
}

func (f *authzFixture) putPluginServers(t *testing.T, body string) []any {
	t.Helper()
	recorder := f.do(t, http.MethodPut, "/api/admin/plugins/secret-probe/config", body, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("config update answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "attic-token") || strings.Contains(recorder.Body.String(), "cellar-token") {
		t.Errorf("a clear-text password reached the answer: %s", recorder.Body.String())
	}
	servers, _ := f.storedPluginConfig(t)["servers"].([]any)
	return servers
}

// Lists are saved whole, so each entry has to find its own password whatever happens to the others
func TestListEntriesKeepTheirOwnPassword(t *testing.T) {
	f := pluginSecretFixture(t)
	servers := f.putPluginServers(t, `{"servers":[{"name":"Attic","token":"attic-token"},{"name":"Cellar","token":"cellar-token"}]}`)
	if len(servers) != 2 {
		t.Fatalf("stored %v, want two servers", servers)
	}
	attic, cellar := servers[0].(map[string]any), servers[1].(map[string]any)
	if attic["id"] == "" || attic["id"] == cellar["id"] {
		t.Fatalf("the entries have no ids of their own: %v", servers)
	}
	servers = f.putPluginServers(t, `{"servers":[{"id":"`+cellar["id"].(string)+`","name":"Basement","token":"********"},{"id":"unknown","name":"Guest","token":"********"}]}`)
	if len(servers) != 2 {
		t.Fatalf("stored %v, want two servers", servers)
	}
	if kept := servers[0].(map[string]any); kept["token"] != "cellar-token" || kept["name"] != "Basement" || kept["id"] != cellar["id"] {
		t.Errorf("the remaining server is %v", kept)
	}
	if guest := servers[1].(map[string]any); guest["token"] != nil {
		t.Errorf("an entry nobody stored got the password %v", guest["token"])
	}
	if servers = f.putPluginServers(t, `{"region":"us"}`); len(servers) != 2 {
		t.Errorf("saving another field changed the list: %v", servers)
	}
}
