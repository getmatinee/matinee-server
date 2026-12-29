// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the preview set index, the cap it enforces and the library counts that follow it

package api

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func storedStats(t *testing.T, f *authzFixture, library uuid.UUID) libraryStats {
	t.Helper()
	stats, err := f.server.storedLibraryStats(t.Context(), &library)
	if err != nil || len(stats) != 1 {
		t.Fatalf("stored stats of %s: %v, %v", library, stats, err)
	}
	return stats[0]
}

func indexedBytes(t *testing.T, f *authzFixture, fileID uuid.UUID) (int64, bool) {
	t.Helper()
	var bytes int64
	if err := f.db.QueryRow(`SELECT bytes FROM trickplay_sets WHERE media_file_id = $1`, fileID).Scan(&bytes); err != nil {
		return 0, false
	}
	return bytes, true
}

func TestAPublishedSetCountsTowardItsOwnLibraryOnly(t *testing.T) {
	f, root := newPregenFixture(t)
	films, shows := f.seedLibrary(t, true), f.seedLibrary(t, true)
	film := seedPregenVideo(t, f, root, films, 1)
	seedPregenVideo(t, f, root, shows, 2)
	if err := f.server.refreshLibraryStats(t.Context(), nil); err != nil {
		t.Fatal(err)
	}

	f.server.recordTrickplaySet(film, 100)
	if got := storedStats(t, f, films); got.TrickplayReady != 1 || got.TrickplayBytes != 100 {
		t.Errorf("film library previews = %d sets of %d bytes, want 1 of 100", got.TrickplayReady, got.TrickplayBytes)
	}
	if got := storedStats(t, f, shows); got.TrickplayReady != 0 || got.TrickplayBytes != 0 {
		t.Errorf("the other library counted a set it does not hold: %d of %d bytes", got.TrickplayReady, got.TrickplayBytes)
	}

	f.server.recordTrickplaySet(film, 150)
	if got := storedStats(t, f, films); got.TrickplayReady != 1 || got.TrickplayBytes != 150 {
		t.Errorf("a regenerated set counted as %d sets of %d bytes, want 1 of 150", got.TrickplayReady, got.TrickplayBytes)
	}
}

func TestRemovedSetsLeaveTheIndexAndTheirLibraryCount(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	baseDir := f.server.trickplayBaseDir()
	writeTrickplaySet(t, baseDir, fileID)
	f.server.recordTrickplaySet(fileID, 300)
	if err := f.server.refreshLibraryStats(t.Context(), &library); err != nil {
		t.Fatal(err)
	}

	if removed := f.server.removeTrickplaySets([]string{fileID.String(), uuid.NewString()}); removed != 1 {
		t.Errorf("removed %d indexed sets, want 1", removed)
	}
	if _, err := os.Stat(transcode.TrickplayDir(baseDir, fileID.String())); !os.IsNotExist(err) {
		t.Errorf("the set is still on disk: %v", err)
	}
	if _, ok := indexedBytes(t, f, fileID); ok {
		t.Error("the removed set is still indexed")
	}
	if got := storedStats(t, f, library); got.TrickplayReady != 0 || got.TrickplayBytes != 0 {
		t.Errorf("library still counts %d sets of %d bytes", got.TrickplayReady, got.TrickplayBytes)
	}
}

func TestTheCapRemovesTheOldestSetsFirst(t *testing.T) {
	f, root := newPregenFixture(t)
	settings := defaultTranscodingSettings()
	settings.TrickplayCacheMaxGB = 1
	if err := f.server.persistTranscodingSettings(settings); err != nil {
		t.Fatal(err)
	}
	library := f.seedLibrary(t, true)
	baseDir := f.server.trickplayBaseDir()
	now := time.Now().UTC()
	var files []uuid.UUID
	for i, set := range []struct {
		bytes int64
		age   time.Duration
	}{{300 << 20, 3 * time.Hour}, {300 << 20, 2 * time.Hour}, {600 << 20, time.Hour}} {
		fileID := seedPregenVideo(t, f, root, library, i+1)
		writeTrickplaySet(t, baseDir, fileID)
		f.exec(`INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, $2, $3)`, fileID, set.bytes, now.Add(-set.age))
		files = append(files, fileID)
	}

	f.server.enforceTrickplayCap()

	for i, want := range []bool{false, true, true} {
		_, indexed := indexedBytes(t, f, files[i])
		_, err := os.Stat(transcode.TrickplayDir(baseDir, files[i].String()))
		if indexed != want || (err == nil) != want {
			t.Errorf("set %d indexed=%t on disk=%t, want %t", i, indexed, err == nil, want)
		}
	}
	if total, err := f.server.trickplayCacheBytes(t.Context()); err != nil || total > 1<<30 {
		t.Errorf("cache holds %d bytes after the cap, error %v", total, err)
	}
}

func TestReconcileIndexesTheDiskAndKeepsSetsPublishedMeanwhile(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	baseDir := f.server.trickplayBaseDir()
	unindexed := seedPregenVideo(t, f, root, library, 1)
	writeTrickplaySet(t, baseDir, unindexed)
	dir := transcode.TrickplayDir(baseDir, unindexed.String())
	if err := os.WriteFile(filepath.Join(dir, "00001.webp"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	vanished, meanwhile, partial := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, 700, $2)`, vanished, time.Now().UTC().Add(-time.Hour))
	f.exec(`INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, 900, $2)`, meanwhile, time.Now().UTC().Add(time.Hour))
	if err := os.MkdirAll(transcode.TrickplayDir(baseDir, partial.String()), 0o755); err != nil {
		t.Fatal(err)
	}

	f.server.reconcileTrickplayIndex()

	manifest, err := os.Stat(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes, ok := indexedBytes(t, f, unindexed); !ok || bytes != 512+manifest.Size() {
		t.Errorf("the set on disk is indexed=%t with %d bytes, want %d", ok, bytes, 512+manifest.Size())
	}
	if _, ok := indexedBytes(t, f, vanished); ok {
		t.Error("a set gone from disk is still indexed")
	}
	if _, ok := indexedBytes(t, f, meanwhile); !ok {
		t.Error("a set published while the reconcile ran was dropped")
	}
	if _, ok := indexedBytes(t, f, partial); ok {
		t.Error("a directory without a manifest was indexed")
	}
	if got := storedStats(t, f, library); got.TrickplayReady != 1 || got.TrickplayBytes != 512+manifest.Size() {
		t.Errorf("library counts %d sets of %d bytes after the reconcile", got.TrickplayReady, got.TrickplayBytes)
	}
}

// Opening the library settings reads what the last job counted, and a job refreshes its own library only
func TestLibraryCountsFollowTheJobsOfTheirLibrary(t *testing.T) {
	f, root := newPregenFixture(t)
	films, shows := f.seedLibrary(t, true), f.seedLibrary(t, true)
	seedPregenVideo(t, f, root, films, 1)
	seedPregenVideo(t, f, root, shows, 2)
	if got := storedStats(t, f, films); got.MediaCounts["movie"] != 1 {
		t.Fatalf("first read counted %v, want 1 movie", got.MediaCounts)
	}
	storedStats(t, f, shows)
	seedPregenVideo(t, f, root, films, 3)
	seedPregenVideo(t, f, root, shows, 4)
	if got := storedStats(t, f, films); got.MediaCounts["movie"] != 1 {
		t.Errorf("a read recounted to %v before any job ran", got.MediaCounts)
	}

	f.server.libraryChanged(films)
	if got := storedStats(t, f, films); got.MediaCounts["movie"] != 2 || got.Files != 2 {
		t.Errorf("after its job the library counts %v in %d files, want 2 movies", got.MediaCounts, got.Files)
	}
	if got := storedStats(t, f, shows); got.MediaCounts["movie"] != 1 {
		t.Errorf("another library's job recounted this one to %v", got.MediaCounts)
	}
}

func TestConcurrentPublicationCountsOnePreviewSet(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	if err := f.server.refreshLibraryStats(t.Context(), &library); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		workers.Go(func() { ; errors <- f.server.writeTrickplaySet(t.Context(), fileID, 512) })
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	stats := storedStats(t, f, library)
	if stats.TrickplayReady != 1 || stats.TrickplayBytes != 512 {
		t.Fatalf("concurrent publication counted %+v", stats)
	}
}
