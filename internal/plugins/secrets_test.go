// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that plugin passwords and stored values are unreadable in the database and still reach the plugin

package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
)

const secretsManifest = `{"id":"vault","name":"Vault","version":"1.0.0","scopes":["storage"],"config":[
	{"key":"token","label":"Token","type":"password"},
	{"key":"servers","label":"Servers","type":"list","fields":[
		{"key":"name","label":"Name","type":"text"},
		{"key":"token","label":"Token","type":"password"}]}]}`

// Installs the vault plugin with its config and one stored value written in plain text, and loads it
func loadVault(t *testing.T, script string) *Manager {
	t.Helper()
	m := testManager(t)
	m.deps.DB = dbtest.Open(t)
	dir := filepath.Join(m.deps.Dir, "vault")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"manifest.json": secretsManifest, "main.js": script} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		`INSERT INTO plugins (plugin_id, name, version, enabled, manifest, config) VALUES ('vault', 'Vault', '1.0.0', TRUE, '{}',
			'{"token":"top-secret","servers":[{"id":"a","name":"Attic","token":"attic-secret"}]}')`,
		`INSERT INTO plugin_storage (plugin_id, key, value) VALUES ('vault', 'login', 'stored-secret')`,
	} {
		if _, err := m.deps.DB.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Load("vault"); err != nil {
		t.Fatal(err)
	}
	return m
}

func databaseText(t *testing.T, m *Manager) string {
	t.Helper()
	var config, values string
	if err := m.deps.DB.QueryRow(`SELECT config FROM plugins WHERE plugin_id = 'vault'`).Scan(&config); err != nil {
		t.Fatal(err)
	}
	if err := m.deps.DB.QueryRow(`SELECT COALESCE(MAX(value), '') || COALESCE(MIN(value), '') FROM plugin_storage WHERE plugin_id = 'vault'`).Scan(&values); err != nil {
		t.Fatal(err)
	}
	return config + values
}

func TestPlainPluginSecretsAreEncryptedOnLoad(t *testing.T) {
	m := loadVault(t, `
		var config = matinee.getConfig();
		matinee.log([config.token, config.servers[0].token, config.servers[0].name, matinee.storage.get('login')].join(' '));
		matinee.storage.set('fresh', 'fresh-secret');
		matinee.log(matinee.storage.get('fresh'));`)
	logs := m.Logs("vault")
	if len(logs) != 2 || logs[0].Line != "top-secret attic-secret Attic stored-secret" || logs[1].Line != "fresh-secret" {
		t.Errorf("the plugin read %v", logs)
	}
	text := databaseText(t, m)
	for _, plain := range []string{"top-secret", "attic-secret", "stored-secret", "fresh-secret"} {
		if strings.Contains(text, plain) {
			t.Errorf("%q is readable in the database", plain)
		}
	}
	if !strings.Contains(text, "Attic") {
		t.Errorf("a text field inside a list was sealed: %s", text)
	}
}

func TestSecretsOfAnotherServerReadAsMissing(t *testing.T) {
	m := loadVault(t, `
		var config = matinee.getConfig();
		matinee.log(String(config.token) + ' ' + String(config.servers[0].token) + ' ' + String(matinee.storage.get('login')));`)
	m.deps.Secret = "the-secret-of-some-other-server-1"
	if err := m.Load("vault"); err != nil {
		t.Fatal(err)
	}
	if logs := m.Logs("vault"); len(logs) != 1 || logs[0].Line != "undefined undefined null" {
		t.Errorf("the plugin read %v", logs)
	}
}
