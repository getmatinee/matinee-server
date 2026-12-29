// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for what the host object hands to a plugin, its manifest, its events and its failed requests

package plugins

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startPlugin(t *testing.T, m *Manager, manifest Manifest, script string) *Instance {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest.Version, manifest.Main = "1.0.0", "main.js"
	inst, err := newInstance(m, dir, manifest, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(inst.close)
	return inst
}

func waitForLog(t *testing.T, inst *Instance, lines int) []LogLine {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if logs := inst.logLines(); len(logs) >= lines {
			return logs
		}
	}
	t.Fatalf("the plugin logged %v, want %d lines", inst.logLines(), lines)
	return nil
}

func TestThePluginReadsItsManifestUnderTheJSONNames(t *testing.T) {
	inst := startPlugin(t, testManager(t), Manifest{ID: "reader", Name: "Reader", MatineeMin: "2.3.0", Scopes: []string{"network"}},
		`matinee.log([matinee.manifest.id, matinee.manifest.name, matinee.manifest.matinee_min, matinee.manifest.scopes[0]].join(' '))`)
	if logs := inst.logLines(); len(logs) != 1 || logs[0].Line != "reader Reader 2.3.0 network" {
		t.Errorf("the plugin read %v", logs)
	}
}

// Runs under the race detector too, where one shared map would be reported
func TestEveryPluginGetsAnEventOfItsOwn(t *testing.T) {
	m := testManager(t)
	script := `matinee.on('media.added', function (event) {
		var before = event.seen || 0;
		for (var n = 0; n < 200; n++) { event.seen = before + 1; event['k' + n] = n; }
		matinee.log(event.title + ' ' + event.seen);
	});`
	first := startPlugin(t, m, Manifest{ID: "first", Name: "First"}, script)
	second := startPlugin(t, m, Manifest{ID: "second", Name: "Second"}, script)
	m.mu.Lock()
	m.instances["first"], m.instances["second"] = first, second
	m.mu.Unlock()
	payload := map[string]any{"title": "Arrival"}
	m.Emit("media.added", payload)
	for _, inst := range []*Instance{first, second} {
		if logs := waitForLog(t, inst, 1); logs[0].Line != "Arrival 1" {
			t.Errorf("%s heard %q, so it saw what another plugin wrote", inst.manifest.ID, logs[0].Line)
		}
	}
	if len(payload) != 1 {
		t.Errorf("a plugin wrote into the event of the caller: %v", payload)
	}
}

func TestAFailedRequestIsLoggedWithoutItsQuery(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	m := testManager(t)
	m.deps.Debug = func() bool { return true }
	inst := startPlugin(t, m, Manifest{ID: "caller", Name: "Caller", Scopes: []string{"network"}}, `
		['http://`+address+`/api?key=hush-hush', 'http://exa mple/?key=hush-hush'].forEach(function (address) {
			try { matinee.http.fetch(address); } catch (err) { matinee.log('failed ' + err); }
		});`)
	logs := inst.logLines()
	if len(logs) != 3 || !strings.Contains(logs[1].Line, address+"/api") {
		t.Fatalf("the plugin logged %v", logs)
	}
	for _, line := range logs {
		if strings.Contains(line.Line, "hush-hush") {
			t.Errorf("the key reached the log: %s", line.Line)
		}
	}
}
