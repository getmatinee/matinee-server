// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Verifies that a reader sees a whole file or the previous one, and that nothing is left behind

package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestWriteFilePublishesWholeContent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		write    func(path string) error
		want     string
		exists   bool
	}{
		{"a new file is created", "", func(p string) error { return WriteFile(p, []byte("new"), 0o640) }, "new", false},
		{"an existing file is replaced", "old", func(p string) error { return WriteFile(p, []byte("new"), 0o640) }, "new", false},
		{"no-replace creates a new file", "", func(p string) error { return WriteFileNoReplace(p, []byte("new"), 0o640) }, "new", false},
		{"no-replace keeps what somebody else wrote", "theirs", func(p string) error { return WriteFileNoReplace(p, []byte("new"), 0o640) }, "theirs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "saved.txt")
			if tc.existing != "" {
				if err := os.WriteFile(path, []byte(tc.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := tc.write(path)
			if tc.exists != errors.Is(err, fs.ErrExist) || (!tc.exists && err != nil) {
				t.Fatalf("write = %v, want exists=%t", err, tc.exists)
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != tc.want {
				t.Fatalf("content = %q, %v, want %q", body, err, tc.want)
			}
			if names := leftovers(t, dir); len(names) != 1 {
				t.Fatalf("directory holds %v, want only the published file", names)
			}
		})
	}
}

func TestPendingFileStaysInvisibleUntilCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sheet.jpg")
	if err := os.WriteFile(path, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	pending, err := Create(path, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pending.Write([]byte("half")); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(path); string(body) != "previous" {
		t.Fatalf("a reader saw %q before the commit", body)
	}
	pending.Abort()
	if body, _ := os.ReadFile(path); string(body) != "previous" {
		t.Fatalf("an aborted write changed the file to %q", body)
	}
	if names := leftovers(t, dir); len(names) != 1 {
		t.Fatalf("an aborted write left %v behind", names)
	}
	if err := pending.Commit(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("commit after abort = %v, want it refused", err)
	}

	pending, err = Create(path, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pending.Write([]byte("whole")); err != nil {
		t.Fatal(err)
	}
	if err := pending.Commit(); err != nil {
		t.Fatal(err)
	}
	pending.Abort()
	if body, _ := os.ReadFile(path); string(body) != "whole" {
		t.Fatalf("a deferred abort undid the commit, content is %q", body)
	}
}

func TestPublishedFileCarriesTheRequestedMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "saved.nfo")
	if err := WriteFile(path, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("mode = %o, want 640 instead of the 600 a temporary file starts with", got)
	}
}
