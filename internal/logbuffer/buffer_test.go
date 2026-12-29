// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the log buffer's level handling and the stdlib-tee classification

package logbuffer

import (
	"log"
	"strings"
	"testing"
)

// With the tee installed an explicit Log still appends once at its level, so a title containing "Failed" is no error
func TestLogAppendsOnceAtTheGivenLevel(t *testing.T) {
	InstallGlobalLogger()
	before := len(Snapshot(0))

	Log("debug", "backend", "Indexed Failed to Launch (2006)")

	entries := Snapshot(0)
	if got := len(entries) - before; got != 1 {
		t.Fatalf("appended %d entries, want exactly 1", got)
	}
	entry := entries[len(entries)-1]
	if entry.Level != "debug" {
		t.Errorf("level = %q, want debug", entry.Level)
	}
	if entry.Source != "backend" || !strings.Contains(entry.Message, "Failed to Launch") {
		t.Errorf("entry = %+v", entry)
	}
}

func TestTeeClassifiesUncontrolledOutput(t *testing.T) {
	InstallGlobalLogger()
	before := len(Snapshot(0))

	log.Printf("something failed badly")

	entries := Snapshot(0)
	if got := len(entries) - before; got != 1 {
		t.Fatalf("appended %d entries, want exactly 1", got)
	}
	if entry := entries[len(entries)-1]; entry.Level != "error" {
		t.Errorf("level = %q, want error", entry.Level)
	}
}
