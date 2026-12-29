// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Restores album artwork from a portable sidecar on a new catalog scan

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestAlbumSidecarRestoresCustomArtwork(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	library.Paths = []models.LibraryPath{{Path: "music"}}
	for _, path := range []string{"music/Album/track.flac", "music/Album/custom.poster.png", "music/Album/custom.backdrop.png", "music/Album/folder.jpg"} {
		touch(t, root, path)
	}
	body := `<album><title>Album</title><artist>Artist</artist><lockdata>true</lockdata><thumb>custom.poster.png</thumb><fanart>custom.backdrop.png</fanart></album>`
	if err := os.WriteFile(filepath.Join(root, "music/Album/album.nfo"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r.deps.AssetURLFromPath = func(base, path string) *string {
		if path == "" {
			return nil
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(base, path)
		}
		if _, err := os.Stat(path); err != nil {
			return nil
		}
		return &path
	}
	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	var poster, backdrop string
	if err := r.deps.DB.QueryRow(`SELECT COALESCE(poster_url, ''), COALESCE(backdrop_url, '') FROM media WHERE library_id = $1`, library.ID).Scan(&poster, &backdrop); err != nil {
		t.Fatal(err)
	}
	if poster != filepath.Join(root, "music/Album/custom.poster.png") || backdrop != filepath.Join(root, "music/Album/custom.backdrop.png") {
		t.Fatalf("restored artwork = %q, %q", poster, backdrop)
	}
}

func TestAlbumSidecarDoesNotRevertAnImageChosenLater(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	library.Paths = []models.LibraryPath{{Path: "music"}}
	for _, path := range []string{"music/Album/track.flac", "music/Album/custom.poster.png"} {
		touch(t, root, path)
	}
	body := `<album><title>Album</title><artist>Artist</artist><thumb>custom.poster.png</thumb></album>`
	if err := os.WriteFile(filepath.Join(root, "music/Album/album.nfo"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r.deps.AssetURLFromPath = func(base, path string) *string {
		if path == "" {
			return nil
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(base, path)
		}
		return &path
	}
	poster := func() string {
		var url string
		if err := r.deps.DB.QueryRow(`SELECT COALESCE(poster_url, '') FROM media WHERE library_id = $1`, library.ID).Scan(&url); err != nil {
			t.Fatal(err)
		}
		return url
	}
	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	if got := poster(); got != filepath.Join(root, "music/Album/custom.poster.png") {
		t.Fatalf("first scan poster = %q, want the one the sidecar names", got)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media SET poster_url = '/assets/chosen-by-admin.jpg' WHERE library_id = $1`, library.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	if got := poster(); got != "/assets/chosen-by-admin.jpg" {
		t.Fatalf("a later scan changed the poster to %q", got)
	}
}
