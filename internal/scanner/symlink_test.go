// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for directory walks over symlinked folders, where a linked season or album is content and a link loop must still end

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func symlink(t *testing.T, root, target, link string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(link))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", link, err)
	}
	if err := os.Symlink(filepath.Join(root, filepath.FromSlash(target)), full); err != nil {
		t.Fatalf("symlink %s: %v", link, err)
	}
}

// One season-less show, the way processTVSeason expects it
func seedSeries(t *testing.T, r *Scanner, library *models.Library, title, rootRel string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	mediaID := insertMedia(t, r, library, title, "tv_series")
	seriesID := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO tv_series (id, media_id, total_seasons, total_episodes, root_path) VALUES ($1, $2, 0, 0, $3)
	`, seriesID, mediaID, rootRel); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	return mediaID, seriesID
}

func TestSymlinkedSeasonDirIsIndexed(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	touch(t, root, "elsewhere/s1/Show - S01E01.mkv")
	touch(t, root, "elsewhere/s1/Show - S01E02.mkv")
	touch(t, root, "tv/Show/.keep")
	symlink(t, root, "elsewhere/s1", "tv/Show/Season 1")

	if !r.isTVShowDir(context.Background(), filepath.Join(root, "tv/Show")) {
		t.Fatal("a show whose only season is a symlink was not recognized as a show")
	}
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	var pending []pendingEpisodeFetch
	result, err := r.processTVSeason(context.Background(), library, "Show", seriesID, mediaID, 1, filepath.Join(root, "tv/Show/Season 1"), false, jobLogger(func(string, string) {}), map[string]knownMediaFile{}, &pending)
	if err != nil {
		t.Fatalf("season scan: %v", err)
	}
	if result.episodes != 2 {
		t.Errorf("indexed %d episodes through the linked season, want 2", result.episodes)
	}
}

func TestSymlinkedAlbumDirIsCollected(t *testing.T) {
	r, _, root := newFilesystemScanner(t, "music")
	touch(t, root, "elsewhere/album/01.mp3")
	touch(t, root, "music/Artist/.keep")
	symlink(t, root, "elsewhere/album", "music/Artist/Album")

	got := r.collectMusicAlbumDirs(t.Context(), filepath.Join(root, "music"))
	want := filepath.Join(root, "music/Artist/Album")
	if len(got) != 1 || got[0] != want {
		t.Errorf("album dirs = %v, want the linked album %s", got, want)
	}
	if tracks := r.listMusicFilesInDir(want); len(tracks) != 1 {
		t.Errorf("linked album lists %d tracks, want 1", len(tracks))
	}
}

func TestSymlinkLoopTerminates(t *testing.T) {
	r, _, root := newFilesystemScanner(t, "movie")
	touch(t, root, "movies/Film/Film.mkv")
	touch(t, root, "music/Artist/Album/01.mp3")
	symlink(t, root, "movies", "movies/Film/loop")
	symlink(t, root, "music", "music/Artist/Album/loop")

	var files []string
	if err := walkIndexableFiles(context.Background(), "movie", filepath.Join(root, "movies"), jobLogger(func(string, string) {}), func(path string, _ os.FileInfo) {
		files = append(files, strings.TrimPrefix(path, root))
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	if len(files) != 1 || files[0] != "/movies/Film/Film.mkv" {
		t.Errorf("walk through a loop yielded %v, want the one file once", files)
	}
	if albums := r.collectMusicAlbumDirs(t.Context(), filepath.Join(root, "music")); len(albums) != 1 {
		t.Errorf("album walk through a loop yielded %v, want the one album once", albums)
	}
}
