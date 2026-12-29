// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for plugin log levels and the debug-toggle gate

package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDebugLinesFollowTheRuntimeToggle(t *testing.T) {
	debugOn := false
	dir := t.TempDir()
	script := `
		matinee.log('hello info')
		matinee.debug('hidden detail')
	`
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	m := testManager(t)
	m.deps.Debug = func() bool { return debugOn }

	joinLines := func(entries []LogLine) string {
		parts := make([]string, 0, len(entries))
		for _, e := range entries {
			parts = append(parts, e.Line)
		}
		return strings.Join(parts, "\n")
	}

	inst, err := newInstance(m, dir, Manifest{ID: "t", Name: "T", Version: "1.0.0", Main: "main.js"}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	lines := joinLines(inst.logLines())
	inst.close()
	if !strings.Contains(lines, "hello info") || strings.Contains(lines, "hidden detail") {
		t.Fatalf("debug off: lines = %q", lines)
	}

	debugOn = true
	inst, err = newInstance(m, dir, Manifest{ID: "t", Name: "T", Version: "1.0.0", Main: "main.js"}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	lines = joinLines(inst.logLines())
	inst.close()
	if !strings.Contains(lines, "hello info") || !strings.Contains(lines, "hidden detail") {
		t.Fatalf("debug on: lines = %q", lines)
	}
}
