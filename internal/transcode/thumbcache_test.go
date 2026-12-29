// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The artwork variant cache needs a bound, since every metadata refresh orphans the previous variants

package transcode

import (
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeVariant(t *testing.T, dir, name string, size int, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatalf("chtimes %s: %v", name, err)
	}
	return path
}

func TestThumbCacheDropsTheOldestUntilItFits(t *testing.T) {
	base := t.TempDir()
	dir := thumbDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	oldest := writeVariant(t, dir, "a.jpg", 400, 72*time.Hour)
	middle := writeVariant(t, dir, "b.png", 400, 48*time.Hour)
	newest := writeVariant(t, dir, "c.jpg", 400, time.Hour)

	PruneThumbCache(base, 900)

	if _, err := os.Stat(oldest); !os.IsNotExist(err) {
		t.Error("the oldest variant survived a sweep it should not have")
	}
	for _, keep := range []string{middle, newest} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s was deleted although the cache already fit", filepath.Base(keep))
		}
	}
}

func TestThumbCacheLeavesAFittingCacheAlone(t *testing.T) {
	base := t.TempDir()
	dir := thumbDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	kept := writeVariant(t, dir, "a.jpg", 100, 72*time.Hour)

	PruneThumbCache(base, 1000)

	if _, err := os.Stat(kept); err != nil {
		t.Error("a cache within its budget was pruned anyway")
	}
}

func TestThumbCacheCountsRendersInFlightWithoutDeletingThem(t *testing.T) {
	base := t.TempDir()
	dir := thumbDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	inFlight := writeVariant(t, dir, "d.jpg.1234.tmp", 800, time.Minute)
	finished := writeVariant(t, dir, "e.jpg", 400, 72*time.Hour)

	PruneThumbCache(base, 500)

	if _, err := os.Stat(inFlight); err != nil {
		t.Error("a render in flight was deleted")
	}
	if _, err := os.Stat(finished); !os.IsNotExist(err) {
		t.Error("the finished variant survived although the in-flight bytes push the cache over")
	}
}

func TestThumbCacheIgnoresAnAbsentDirectoryAndAnUnsetBudget(t *testing.T) {
	base := t.TempDir()
	PruneThumbCache(base, 1000)
	PruneThumbCache("", 1000)
	PruneThumbCache(base, 0)
}

func TestAnExtraStillSkipsTheOpeningFrames(t *testing.T) {
	cases := []struct {
		duration, want float64
	}{
		{120, 30},
		{8, 2},
		{0, 0},
		{-1, 0},
	}
	for _, tc := range cases {
		if got := ExtraStillOffset(tc.duration); got != tc.want {
			t.Errorf("ExtraStillOffset(%v) = %v, want %v", tc.duration, got, tc.want)
		}
	}
}

// Titles deleted with their extras leave stills no scan removes, so the maintenance sweep takes every still nobody owns
func TestCleanupRemovesOnlyStillsOfUnknownExtras(t *testing.T) {
	cache := t.TempDir()
	dir := ExtraStillDir(cache)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kept.jpg", "gone.jpg", "kept.jpg.123.tmp.jpg", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	removed := CleanupExtraStills(cache, func(id string) bool { return id == "kept" })
	if len(removed) != 1 || removed[0] != "gone" {
		t.Errorf("removed %v, want only gone", removed)
	}
	for name, want := range map[string]bool{"kept.jpg": true, "gone.jpg": false, "kept.jpg.123.tmp.jpg": true, "notes.txt": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s present = %v, want %v", name, err == nil, want)
		}
	}
	if got := ExtraStillPath(cache, "abc"); got != filepath.Join(cache, "extras", "abc.jpg") {
		t.Errorf("still path = %q", got)
	}
}

// The frame comes from a quarter into the file, so a video that opens on black still gets a picture of its content
func TestExtraStillComesFromAQuarterIn(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG to render a real still")
	}
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "extra.mkv"), filepath.Join(dir, "still.jpg")
	runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "color=black:s=1280x720:r=25:d=1",
		"-f", "lavfi", "-i", "color=white:s=1280x720:r=25:d=7", "-filter_complex", "[0][1]concat=n=2:v=1",
		"-c:v", "libx264", "-preset", "ultrafast", src)
	if err := RenderExtraStill(t.Context(), ffmpeg, src, dest, 8); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	img, err := jpeg.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 640 {
		t.Errorf("still is %d px wide, want 640", img.Bounds().Dx())
	}
	if r, _, _, _ := img.At(320, 180).RGBA(); r < 0x8000 {
		t.Errorf("the still shows the black opening, red channel %#x", r)
	}
}
