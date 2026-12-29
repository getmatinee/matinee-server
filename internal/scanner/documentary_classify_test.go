// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the movie-or-series verdict a documentary folder gets from the names of its files

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestClassifyDocumentaryDir(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"year numbered seasons are a series", []string{
			"Xenius - S2014E180 - Die Entstehung des Universums.mkv",
			"Xenius - S2015E104 - Wasserkreislauf.mkv",
		}, "series"},
		{"plain season numbers are a series", []string{
			"Doku - S01E01 - Anfang.mkv",
			"Doku - S01E02 - Ende.mkv",
		}, "series"},
		{"a single film stays a movie", []string{"Apollo 13 (1995).mkv"}, "movie"},
		{"a two-part film stays a movie", []string{
			"Deep Blue CD1.mkv",
			"Deep Blue CD2.mkv",
		}, "movie"},
		{"a resolution is not an episode marker", []string{
			"Doku 1920x800.mkv",
			"Doku Zwei 1920x800.mkv",
		}, "movie"},
	}
	scanner := &Scanner{}
	for _, c := range cases {
		dir := t.TempDir()
		for _, name := range c.files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
				t.Fatalf("seed %s: %v", name, err)
			}
		}
		if got, err := scanner.classifyDocumentaryDir(context.Background(), dir, "", jobLogger(func(string, string) {})); err != nil || got != c.want {
			t.Errorf("%s: classifyDocumentaryDir = %q, want %q", c.name, got, c.want)
		}
	}
}

// Sidecars named after the film mark a movie the same way movie.nfo does
func TestClassifyDocumentaryDirReadsTheNamedSidecar(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Doku - S01E01.mkv", "Doku - S01E02.mkv", "Doku - S01E01.nfo"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	if got, err := (&Scanner{}).classifyDocumentaryDir(context.Background(), dir, "", jobLogger(func(string, string) {})); err != nil || got != "movie" {
		t.Errorf("classifyDocumentaryDir = %q, want movie from the named nfo", got)
	}
}

// Series that spread their parts over unnamed subfolders stay whole
func TestDocumentaryDirsDescendIntoGroupingFolders(t *testing.T) {
	seed := func(t *testing.T, paths ...string) string {
		t.Helper()
		root := t.TempDir()
		for _, rel := range paths {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
				t.Fatalf("seed %s: %v", rel, err)
			}
		}
		return root
	}
	scanner := &Scanner{}

	genre := seed(t,
		"Planet Earth/Season 1/Planet Earth - S01E01.mkv",
		"Blue Planet/Temporada 1/Blue Planet - S01E01.mkv",
		"Apollo 13 (1995)/Apollo 13 (1995).mkv",
		"Apollo 13 (1995)/Apollo 13 (1995).nfo",
	)
	got := scanner.documentaryDirs(genre)
	if len(got) != 3 {
		t.Fatalf("a genre folder yields its %d children, got %v", 3, got)
	}
	for _, dir := range got {
		if dir == genre {
			t.Fatalf("the genre folder itself must not be classified, got %v", got)
		}
	}

	parts := seed(t,
		"Cosmos/Part 1/Cosmos - S01E01.mkv",
		"Cosmos/Part 2/Cosmos - S01E02.mkv",
	)
	show := filepath.Join(parts, "Cosmos")
	if got := scanner.documentaryDirs(show); len(got) != 1 || got[0] != show {
		t.Fatalf("unnamed part folders keep the show whole, got %v", got)
	}
	if kind, err := scanner.classifyDocumentaryDir(context.Background(), show, "", jobLogger(func(string, string) {})); err != nil || kind != "series" {
		t.Errorf("classifyDocumentaryDir = %q, want series", kind)
	}

	sidecars := seed(t,
		"Planet Earth/Season 1/Planet Earth - S01E01.mkv",
		"Planet Earth/Season 1/Planet Earth - S01E01.nfo",
	)
	show = filepath.Join(sidecars, "Planet Earth")
	if got := scanner.documentaryDirs(show); len(got) != 1 || got[0] != show {
		t.Fatalf("episode sidecars inside a season folder never split the show, got %v", got)
	}

	flat := seed(t, "Apollo 13 (1995)/Apollo 13 (1995).mkv")
	film := filepath.Join(flat, "Apollo 13 (1995)")
	if got := scanner.documentaryDirs(film); len(got) != 1 || got[0] != film {
		t.Fatalf("a folder holding video is classified as a whole, got %v", got)
	}
}
