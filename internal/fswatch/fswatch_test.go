// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the name filter, folder units, the debouncer and the folder poll, which hold on every platform

package fswatch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestOnlyMediaAndSubtitleNamesCount(t *testing.T) {
	cases := []struct {
		libraryType string
		name        string
		want        bool
	}{
		{"movie", "Film.mkv", true},
		{"movie", "Film.en.srt", true},
		{"music", "Film.en.srt", false},
		{"music", "01 Song.flac", true},
		{"movie", "Film.nfo", false},
		{"movie", "poster.jpg", false},
		{"music", "01 Song.lrc", false},
		{"movie", ".Film.nfo-123456.tmp", false},
		{"movie", ".poster.jpg-9.tmp", false},
		{"movie", "Film.mkv.part", false},
		{"movie", "._Film.mkv", false},
		{"movie", "sample.mkv", false},
		{"movie", "Film-trailer.mkv", true},
		{"movie", "Film-featurette.mp4", true},
		{"music", "Film-trailer.mkv", false},
		{"movie", "Thumbs.db", false},
	}
	for _, tc := range cases {
		if got := countsAsMedia(tc.libraryType, tc.name); got != tc.want {
			t.Errorf("countsAsMedia(%q, %q) = %v, want %v", tc.libraryType, tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		libraryType, name string
		want              bool
	}{
		{"movie", "@eaDir", true}, {"music", "@eaDir", true}, {"tv", "Episode.trickplay", true},
		{"movie", "Extras", false}, {"movie", "Samples", true}, {"music", "Interviews", false}, {"tv", "Season 1", false},
	} {
		if got := prunedDir(tc.libraryType, tc.name); got != tc.want {
			t.Errorf("prunedDir(%q, %q) = %v, want %v", tc.libraryType, tc.name, got, tc.want)
		}
	}
}

func TestChangesMapToTheTopLevelFolderOfTheirRoot(t *testing.T) {
	root := filepath.FromSlash("/media/tv")
	cases := []struct {
		path   string
		isDir  bool
		unit   string
		inRoot bool
	}{
		{"/media/tv/Show/Season 1/e1.mkv", false, "/media/tv/Show", true},
		{"/media/tv/Show", true, "/media/tv/Show", true},
		{"/media/tv/loose.mkv", false, "", true},
		{"/media/tv", true, "", true},
		{"/media/tv-old/Show/e1.mkv", false, "", false},
		{"/media/elsewhere/e1.mkv", false, "", false},
	}
	for _, tc := range cases {
		unit, inRoot := unitOf(root, filepath.FromSlash(tc.path), tc.isDir)
		if unit != filepath.FromSlash(tc.unit) || inRoot != tc.inRoot {
			t.Errorf("unitOf(%q) = (%q, %v), want (%q, %v)", tc.path, unit, inRoot, tc.unit, tc.inRoot)
		}
	}
}

func TestCopyInProgressKeepsPostponingItsFolder(t *testing.T) {
	s := newSettler(time.Minute)
	library := uuid.New()
	start := time.Now()
	for _, at := range []time.Duration{0, 30 * time.Second, 59 * time.Second} {
		s.touch(library, "/media/tv/Show", "/media/tv/Show/e1.mkv", start.Add(at))
	}
	if got := s.due(start.Add(60*time.Second), nil); len(got) != 0 {
		t.Errorf("a folder written a second ago was released: %v", got)
	}
	got := s.due(start.Add(119*time.Second), nil)
	if !slices.Equal(got[library].folders, []string{"/media/tv/Show"}) {
		t.Errorf("released = %v, want the folder once it was quiet for a minute", got)
	}
	if last := start.Add(59 * time.Second); !got[library].changedAt.Equal(last) {
		t.Errorf("last change = %v, want the last write at %v", got[library].changedAt, last)
	}
	if again := s.due(start.Add(10*time.Minute), nil); len(again) != 0 {
		t.Errorf("a released folder came back: %v", again)
	}
}

func TestQuietFoldersFlushTogetherPerLibrary(t *testing.T) {
	s := newSettler(time.Minute)
	movies, shows := uuid.New(), uuid.New()
	start := time.Now()
	s.touch(movies, "/m/A", "", start)
	s.touch(movies, "/m/B", "", start.Add(time.Second))
	s.touch(shows, "/t/C", "", start.Add(2*time.Second))
	got := s.due(start.Add(2*time.Minute), nil)
	if !slices.Equal(got[movies].folders, []string{"/m/A", "/m/B"}) || !slices.Equal(got[shows].folders, []string{"/t/C"}) {
		t.Errorf("batches = %v, want one per library", got)
	}
}

func TestManyFoldersBecomeAWholeLibraryScan(t *testing.T) {
	s := newSettler(time.Minute)
	library := uuid.New()
	start := time.Now()
	for i := 0; i <= maxFolders; i++ {
		s.touch(library, filepath.Join("/m", uuid.NewString()), "", start)
	}
	got := s.due(start.Add(2*time.Minute), nil)
	if batch, ok := got[library]; !ok || batch.folders != nil {
		t.Errorf("batch = %v, want a whole-library request", got)
	}
}

func TestWholeLibraryRequestAbsorbsFolders(t *testing.T) {
	s := newSettler(time.Minute)
	library := uuid.New()
	start := time.Now()
	s.touch(library, "/m/A", "", start)
	s.touch(library, "", "", start.Add(10*time.Second))
	s.touch(library, "/m/B", "", start.Add(50*time.Second))
	if got := s.due(start.Add(80*time.Second), nil); len(got) != 0 {
		t.Errorf("a whole request was released while a folder of it was still changing: %v", got)
	}
	got := s.due(start.Add(2*time.Minute), nil)
	if batch, ok := got[library]; !ok || batch.folders != nil {
		t.Errorf("batch = %v, want one whole-library request", got)
	}
}

func TestStillWritingFilePostponesItsFolder(t *testing.T) {
	s := newSettler(time.Minute)
	library := uuid.New()
	start := time.Now()
	s.touch(library, "/m/A", "/m/A/a.mkv", start)
	writing := true
	ready := func(files []string) bool { return !writing || !slices.Contains(files, "/m/A/a.mkv") }
	if got := s.due(start.Add(2*time.Minute), ready); len(got) != 0 {
		t.Errorf("a folder whose file is still open was released: %v", got)
	}
	writing = false
	if got := s.due(start.Add(4*time.Minute), ready); !slices.Equal(got[library].folders, []string{"/m/A"}) {
		t.Errorf("batch = %v, want the folder once the writer closed the file", got)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

var bumps = time.Now().Add(time.Hour)

// Second-granular file systems would hide two changes inside one tick, so every change moves the folder time on by hand
func bump(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		bumps = bumps.Add(time.Minute)
		if err := os.Chtimes(dir, bumps, bumps); err != nil {
			t.Fatal(err)
		}
	}
}

func settledSweep(t *testing.T, p *poller) ([]string, bool) {
	t.Helper()
	if units, whole, err := p.sweep(context.Background(), true); err != nil || whole || len(units) != 0 {
		t.Fatalf("the sweep that first sees a change reported (%v, %v, %v), want nothing until it settles", units, whole, err)
	}
	units, whole, err := p.sweep(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return units, whole
}

func TestPollFindsAddRemoveAndRenameInNestedSeason(t *testing.T) {
	root := t.TempDir()
	season := filepath.Join(root, "Show", "Season 01")
	write(t, filepath.Join(season, "e1.mkv"), "1")
	write(t, filepath.Join(root, "Other", "Season 01", "o1.mkv"), "1")
	p, err := newPoller(context.Background(), Root{LibraryType: "tv", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	if units, whole, _ := p.sweep(context.Background(), true); whole || len(units) != 0 {
		t.Fatalf("an unchanged tree reported %v", units)
	}

	steps := []struct {
		name   string
		change func()
	}{
		{"add", func() { write(t, filepath.Join(season, "e2.mkv"), "2") }},
		{"remove", func() { _ = os.Remove(filepath.Join(season, "e1.mkv")) }},
		{"rename", func() { _ = os.Rename(filepath.Join(season, "e2.mkv"), filepath.Join(season, "e2 better.mkv")) }},
	}
	for _, step := range steps {
		step.change()
		bump(t, season)
		units, whole := settledSweep(t, p)
		if whole || !slices.Equal(units, []string{filepath.Join(root, "Show")}) {
			t.Errorf("%s reported (%v, %v), want only the show", step.name, units, whole)
		}
	}
}

func TestPollWaitsUntilAGrowingFileIsStable(t *testing.T) {
	root := t.TempDir()
	movie := filepath.Join(root, "Film")
	write(t, filepath.Join(movie, "old.mkv"), "x")
	p, err := newPoller(context.Background(), Root{LibraryType: "movie", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(movie, "Film.mkv"), "a")
	bump(t, movie)
	if units, _, _ := p.sweep(context.Background(), true); len(units) != 0 {
		t.Fatalf("a new file was reported at once: %v", units)
	}
	write(t, filepath.Join(movie, "Film.mkv"), "ab")
	if units, _, _ := p.sweep(context.Background(), false); len(units) != 0 {
		t.Fatalf("a file that is still growing was reported: %v", units)
	}
	grown := p.changedAt
	units, _, _ := p.sweep(context.Background(), false)
	if !slices.Equal(units, []string{movie}) {
		t.Errorf("reported %v, want the folder once two listings agree", units)
	}
	if !p.changedAt.Equal(grown) {
		t.Errorf("last change = %v, want the listing that saw the file grow at %v", p.changedAt, grown)
	}
}

func TestPollIgnoresMatineeSidecarsAndPrunedFolders(t *testing.T) {
	root := t.TempDir()
	movie := filepath.Join(root, "Film")
	write(t, filepath.Join(movie, "Film.mkv"), "x")
	p, err := newPoller(context.Background(), Root{LibraryType: "movie", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Film.nfo", "Film.poster.jpg", "Film.lrc", ".Film.nfo-1.tmp", "@eaDir/thumb.jpg", "Film.trickplay/1.jpg"} {
		write(t, filepath.Join(movie, name), "x")
	}
	bump(t, movie)
	for range 3 {
		if units, whole, _ := p.sweep(context.Background(), true); whole || len(units) != 0 {
			t.Fatalf("files a scan never indexes reported (%v, %v)", units, whole)
		}
	}
}

func TestPollMapsRootLevelChanges(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Gone", "g.mkv"), "x")
	write(t, filepath.Join(root, "Kept", "k.mkv"), "x")
	p, err := newPoller(context.Background(), Root{LibraryType: "movie", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "Gone")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "New", "n.mkv"), "x")
	bump(t, root)
	units, whole := settledSweep(t, p)
	if whole || !slices.Equal(units, []string{filepath.Join(root, "Gone"), filepath.Join(root, "New")}) {
		t.Errorf("reported (%v, %v), want the removed and the added folder", units, whole)
	}
	write(t, filepath.Join(root, "loose.mkv"), "x")
	bump(t, root)
	if _, whole := settledSweep(t, p); !whole {
		t.Error("a media file directly in the root did not ask for the whole library")
	}
}

func TestSymlinkLoopIsWalkedOnce(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "a.mkv"), "x")
	if err := os.Symlink(root, filepath.Join(root, "a", "loop")); err != nil {
		t.Skip("symlinks are not available")
	}
	folders, _ := walkFolders(context.Background(), Root{LibraryType: "movie", Path: root})
	if !slices.Equal(folders, []string{root, filepath.Join(root, "a")}) {
		t.Errorf("walked %v, want each folder once", folders)
	}
	p, err := newPoller(context.Background(), Root{LibraryType: "movie", Path: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.folders) != 2 {
		t.Errorf("the poll holds %d folders, want 2", len(p.folders))
	}
}
