// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Verifies lyric sidecar ownership, lossless imports, and replacement safety

package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLyricsSidecarOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, before         string
		managed, edit, clear bool
		want                 string
	}{
		{name: "create", want: "new words"},
		{name: "update generated", before: "old words", managed: true, want: "new words"},
		{name: "preserve user lyrics", before: "user words", want: "user words"},
		{name: "preserve edited export", before: "old words", managed: true, edit: true, want: "edited words"},
		{name: "clear generated", before: "old words", managed: true, clear: true},
		{name: "keep user lyrics on clear", before: "user words", clear: true, want: "user words"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			track := filepath.Join(t.TempDir(), "song.flac")
			if err := os.WriteFile(track, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			path := LyricsSidecarPath(track)
			if tc.managed {
				if err := WriteLyricsSidecar(track, tc.before); err != nil {
					t.Fatal(err)
				}
			} else if tc.before != "" {
				if err := os.WriteFile(path, []byte(tc.before), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.edit {
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				body = []byte(strings.ReplaceAll(string(body), tc.before, "edited words"))
				if err := os.WriteFile(path, body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			text := "new words"
			if tc.clear {
				text = ""
			}
			if err := WriteLyricsSidecar(track, text); err != nil {
				t.Fatal(err)
			}
			if got := ReadLyricsSidecar(track); got != tc.want {
				t.Fatalf("lyrics = %q, want %q", got, tc.want)
			}
			leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(track), ".matinee-lyrics-*"))
			if err != nil || len(leftovers) != 0 {
				t.Fatalf("temporary files = %v, %v", leftovers, err)
			}
		})
	}
}

func TestLyricsSidecarLeavesUnchangedFilesUntouched(t *testing.T) {
	track := filepath.Join(t.TempDir(), "song.flac")
	if err := os.WriteFile(track, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("ä", MaxLyricsBytes/2)
	if err := WriteLyricsSidecar(track, text); err != nil {
		t.Fatal(err)
	}
	if got := ReadLyricsSidecar(track); got != text {
		t.Fatalf("roundtrip length = %d, want %d", len(got), len(text))
	}
	path := LyricsSidecarPath(track)
	old := time.Unix(1600000000, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := WriteLyricsSidecar(track, text); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(old) {
		t.Fatalf("unchanged sidecar rewritten: %v, %v", info, err)
	}
}

func TestLyricsSidecarRequiresAnExistingTrack(t *testing.T) {
	track := filepath.Join(t.TempDir(), "missing.flac")
	if err := WriteLyricsSidecar(track, "words"); !os.IsNotExist(err) {
		t.Fatalf("write missing track = %v", err)
	}
	if _, err := os.Stat(LyricsSidecarPath(track)); !os.IsNotExist(err) {
		t.Fatalf("created orphan lyrics: %v", err)
	}
}
