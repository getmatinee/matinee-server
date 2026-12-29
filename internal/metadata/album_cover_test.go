// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Covers shipped with an album rip win over the provider cover, also for albums split into per-disc folders

package metadata

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

func TestLocalAlbumCoverWinsOverProvider(t *testing.T) {
	db := dbtest.Open(t)
	libraryID, mediaID := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'cover-scratch', 'music')`, libraryID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO media (id, library_id, title, media_type, poster_url) VALUES ($1, $2, 'Album', 'music', '/provider.jpg')`, mediaID, libraryID); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	ctx := ApplyContext{Context: context.Background(), DB: db, AssetURL: func(dir, path string) *string {
		url := "/assets/" + filepath.Base(path)
		return &url
	}}
	poster := func() string {
		var url string
		if err := db.QueryRow(`SELECT COALESCE(poster_url, '') FROM media WHERE id = $1`, mediaID).Scan(&url); err != nil {
			t.Fatalf("read poster: %v", err)
		}
		return url
	}

	album := t.TempDir()
	track := filepath.Join(album, "01 - Intro.flac")
	if got := ctx.keepLocalAlbumCover(mediaID, album, track); got != "" {
		t.Fatalf("a folder without a cover yields %q, want nothing", got)
	}
	if poster() != "/provider.jpg" {
		t.Fatal("without a local cover the stored poster must stay")
	}

	if err := os.WriteFile(filepath.Join(album, "folder.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed cover: %v", err)
	}
	if got := ctx.keepLocalAlbumCover(mediaID, album, track); got != filepath.Join(album, "folder.jpg") {
		t.Fatalf("cover = %q, want the folder.jpg", got)
	}
	if poster() != "/assets/folder.jpg" {
		t.Errorf("poster = %q, want the local cover", poster())
	}

	disc := filepath.Join(album, "CD2")
	if err := os.MkdirAll(disc, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	discTrack := filepath.Join(disc, "01 - More.flac")
	if got := ctx.keepLocalAlbumCover(mediaID, disc, discTrack); got != filepath.Join(album, "folder.jpg") {
		t.Fatalf("cover for a disc folder = %q, want the album folder's cover", got)
	}
}
