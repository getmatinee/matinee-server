// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the inotify backend, its watch budget and the root supervision around it

//go:build linux

package fswatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestNetworkFileSystemsPoll(t *testing.T) {
	cifsOnArm := int32(-11317950)
	cases := []struct {
		magic uint32
		name  string
		polls bool
	}{
		{0x6969, "NFS", true},
		{0xff534d42, "CIFS", true},
		{uint32(cifsOnArm), "CIFS", true},
		{0xfe534d42, "SMB", true},
		{0x65735546, "FUSE", true},
		{0x01021997, "9P", true},
		{0xef53, "", false},
		{0x01021994, "", false},
	}
	for _, tc := range cases {
		name, polls := magicName(tc.magic)
		if name != tc.name || polls != tc.polls {
			t.Errorf("magicName(%#x) = (%q, %v), want (%q, %v)", tc.magic, name, polls, tc.name, tc.polls)
		}
	}
}

type recorder struct {
	mu      sync.Mutex
	batches [][]string
	signal  chan struct{}
}

func newRecorder() *recorder {
	return &recorder{signal: make(chan struct{}, 64)}
}

func (r *recorder) changed(_ uuid.UUID, folders []string, _ time.Time) {
	r.mu.Lock()
	if folders == nil {
		folders = []string{"*"}
	}
	r.batches = append(r.batches, folders)
	r.mu.Unlock()
	r.signal <- struct{}{}
}

func (r *recorder) wait(t *testing.T) []string {
	t.Helper()
	select {
	case <-r.signal:
	case <-time.After(10 * time.Second):
		t.Fatal("no change was reported")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.batches[len(r.batches)-1]
}

func (r *recorder) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-r.signal:
		r.mu.Lock()
		defer r.mu.Unlock()
		t.Fatalf("a change was reported: %v", r.batches[len(r.batches)-1])
	case <-time.After(d):
	}
}

func fastTimings(t *testing.T) {
	t.Helper()
	saved := []time.Duration{settleQuiet, pollSettle, rootCheckEvery, closeWait}
	settleQuiet, pollSettle, rootCheckEvery, closeWait = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, 5*time.Second
	t.Cleanup(func() { settleQuiet, pollSettle, rootCheckEvery, closeWait = saved[0], saved[1], saved[2], saved[3] })
}

func startWatcher(t *testing.T, root Root, pollEvery time.Duration) (*Watcher, *recorder) {
	t.Helper()
	rec := newRecorder()
	w := New(Options{Changed: rec.changed})
	t.Cleanup(w.Close)
	w.Update([]Root{root}, pollEvery)
	return w, rec
}

func waitState(t *testing.T, w *Watcher, ok func(State) bool) State {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if states := w.States(); len(states) == 1 && ok(states[0]) {
			return states[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state never matched, last %v", w.States())
	return State{}
}

func eventsOn(t *testing.T, root string) {
	t.Helper()
	if name := networkFS(root); name != "" {
		t.Skipf("the temp folder is on %s, which polls", name)
	}
}

func TestInotifyReportsANewFolderAndItsFiles(t *testing.T) {
	fastTimings(t)
	root := t.TempDir()
	eventsOn(t, root)
	write(t, filepath.Join(root, "Old Show", "Season 1", "e1.mkv"), "x")
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "tv", Path: root}, time.Hour)
	before := waitState(t, w, func(s State) bool { return s.Mode == Events }).Folders

	write(t, filepath.Join(root, "New Show", "Season 01", "e1.mkv"), "x")
	if got := rec.wait(t); !slices.Equal(got, []string{filepath.Join(root, "New Show")}) {
		t.Fatalf("reported %v, want the new show", got)
	}
	waitState(t, w, func(s State) bool { return s.Folders == before+2 })
	write(t, filepath.Join(root, "New Show", "Season 01", "e2.mkv"), "x")
	if got := rec.wait(t); !slices.Equal(got, []string{filepath.Join(root, "New Show")}) {
		t.Errorf("a file in the new season folder reported %v, so the folder is not watched", got)
	}
}

func TestMatineeWritesBesideMediaNeverTriggerAScan(t *testing.T) {
	fastTimings(t)
	root := t.TempDir()
	eventsOn(t, root)
	show := filepath.Join(root, "Show")
	write(t, filepath.Join(show, "Season 1", "Show - S01E01.mkv"), "x")
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "tv", Path: root}, time.Hour)
	waitState(t, w, func(s State) bool { return s.Mode == Events })

	for _, name := range []string{"tvshow.nfo", "poster.jpg", "Season 1/Show - S01E01.nfo", "Season 1/Show - S01E01-thumb.jpg", "Season 1/Show - S01E01.lrc"} {
		if err := atomicfile.WriteFile(filepath.Join(show, name), []byte("<x/>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec.quiet(t, 5*settleQuiet)
	write(t, filepath.Join(show, "Season 1", "Show - S01E02.mkv"), "x")
	if got := rec.wait(t); !slices.Equal(got, []string{show}) {
		t.Errorf("reported %v, want the show once a video arrived", got)
	}
}

func TestWatchLimitFallsBackToPolling(t *testing.T) {
	fastTimings(t)
	calls := 0
	saved := addWatch
	addWatch = func(fs *fsnotify.Watcher, dir string) error {
		calls++
		if calls == 3 {
			return unix.ENOSPC
		}
		return fs.Add(dir)
	}
	t.Cleanup(func() { addWatch = saved })
	root := t.TempDir()
	eventsOn(t, root)
	for _, show := range []string{"A", "B", "C"} {
		write(t, filepath.Join(root, show, "Season 1", "e1.mkv"), "x")
	}
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "tv", Path: root}, 50*time.Millisecond)
	state := waitState(t, w, func(s State) bool { return s.Mode == Poll })
	if state.Reason != ReasonWatchLimit || state.Needed == 0 {
		t.Errorf("state = %+v, want a watch_limit poll that names the limit it needs", state)
	}
	w.mu.Lock()
	held := w.held
	w.mu.Unlock()
	if held != 0 {
		t.Errorf("%d watches are left after falling back", held)
	}
	write(t, filepath.Join(root, "D", "Season 1", "e1.mkv"), "x")
	bump(t, root)
	if got := rec.wait(t); !slices.Equal(got, []string{filepath.Join(root, "D")}) {
		t.Errorf("the poll reported %v, want the new show", got)
	}
}

// Polls run for as long as the server does, so a line per sweep would bury the rest of the log
func TestAPollLogsOnlyWhenTheFolderCountChanges(t *testing.T) {
	fastTimings(t)
	saved := addWatch
	addWatch = func(*fsnotify.Watcher, string) error { return unix.ENOSPC }
	t.Cleanup(func() { addWatch = saved })
	root := t.TempDir()
	eventsOn(t, root)
	write(t, filepath.Join(root, "A", "Season 1", "e1.mkv"), "x")

	compared := make(chan string, 1024)
	w := New(Options{Changed: func(uuid.UUID, []string, time.Time) {}, Logf: func(_, format string, args ...any) {
		if line := fmt.Sprintf(format, args...); strings.HasPrefix(line, "Compared ") {
			compared <- line
		}
	}})
	t.Cleanup(w.Close)
	w.Update([]Root{{Library: uuid.New(), LibraryType: "tv", Path: root}}, 10*time.Millisecond)
	next := func() string {
		select {
		case line := <-compared:
			return line
		case <-time.After(10 * time.Second):
			t.Fatal("no sweep was logged")
			return ""
		}
	}
	first := next()
	time.Sleep(500 * time.Millisecond)
	if extra := len(compared); extra != 0 {
		t.Errorf("%d more lines followed %q while nothing changed", extra, first)
	}
	write(t, filepath.Join(root, "B", "Season 1", "e1.mkv"), "x")
	bump(t, root)
	if second := next(); !strings.HasPrefix(second, "Compared 5 folders") {
		t.Errorf("after a new show the log says %q, want the new folder count", second)
	}
}

func TestBudgetLeavesHeadroomForOtherProcesses(t *testing.T) {
	fastTimings(t)
	savedLimit, savedAdd := watchLimit, addWatch
	watchLimit = func() int { return 3 }
	calls := 0
	addWatch = func(fs *fsnotify.Watcher, dir string) error {
		calls++
		return fs.Add(dir)
	}
	t.Cleanup(func() { watchLimit, addWatch = savedLimit, savedAdd })
	root := t.TempDir()
	eventsOn(t, root)
	write(t, filepath.Join(root, "A", "Season 1", "e1.mkv"), "x")
	w, _ := startWatcher(t, Root{Library: uuid.New(), LibraryType: "tv", Path: root}, time.Hour)
	state := waitState(t, w, func(s State) bool { return s.Mode == Poll })
	if state.Reason != ReasonWatchLimit || calls != 0 {
		t.Errorf("state = %+v after %d watches, want a poll before the first watch", state, calls)
	}
}

func TestOverflowScansWholeEventLibraries(t *testing.T) {
	fastTimings(t)
	root := t.TempDir()
	eventsOn(t, root)
	write(t, filepath.Join(root, "A", "a.mkv"), "x")
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "movie", Path: root}, time.Hour)
	waitState(t, w, func(s State) bool { return s.Mode == Events })
	w.overflow("")
	if got := rec.wait(t); !slices.Equal(got, []string{"*"}) {
		t.Errorf("reported %v, want the whole library", got)
	}
}

func TestRootReappearingRequestsAWholeLibraryScan(t *testing.T) {
	fastTimings(t)
	root := filepath.Join(t.TempDir(), "share")
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "movie", Path: root}, time.Hour)
	waitState(t, w, func(s State) bool { return s.Mode == Unavailable && s.Reason == ReasonUnreachable })
	write(t, filepath.Join(root, "A", "a.mkv"), "x")
	if got := rec.wait(t); !slices.Equal(got, []string{"*"}) {
		t.Errorf("reported %v, want the whole library", got)
	}
	waitState(t, w, func(s State) bool { return s.Mode == Events || s.Mode == Poll })
}

func TestRemountRearmsTheRoot(t *testing.T) {
	fastTimings(t)
	root := t.TempDir()
	eventsOn(t, root)
	other := t.TempDir()
	write(t, filepath.Join(root, "A", "a.mkv"), "x")
	var mounted sync.Mutex
	remounted := false
	saved := statRoot
	statRoot = func(path string) (os.FileInfo, error) {
		mounted.Lock()
		defer mounted.Unlock()
		if remounted && path == root {
			return os.Stat(other)
		}
		return os.Stat(path)
	}
	t.Cleanup(func() { statRoot = saved })
	w, rec := startWatcher(t, Root{Library: uuid.New(), LibraryType: "movie", Path: root}, time.Hour)
	waitState(t, w, func(s State) bool { return s.Mode == Events })
	mounted.Lock()
	remounted = true
	mounted.Unlock()
	if got := rec.wait(t); !slices.Equal(got, []string{"*"}) {
		t.Errorf("reported %v, want the whole library after the remount", got)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	fastTimings(t)
	root := t.TempDir()
	eventsOn(t, root)
	write(t, filepath.Join(root, "A", "a.mkv"), "x")
	library := uuid.New()
	w, rec := startWatcher(t, Root{Library: library, LibraryType: "movie", Path: root}, time.Hour)
	waitState(t, w, func(s State) bool { return s.Mode == Events })
	w.Close()
	write(t, filepath.Join(root, "B", "b.mkv"), "x")
	rec.quiet(t, 5*settleQuiet)
	if states := w.States(); states != nil {
		t.Errorf("states after Close = %v", states)
	}
	w.Update([]Root{{Library: library, LibraryType: "movie", Path: root}}, time.Hour)
	if states := w.States(); states != nil {
		t.Errorf("Update after Close started %v", states)
	}
}
