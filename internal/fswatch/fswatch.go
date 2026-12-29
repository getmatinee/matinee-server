// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package fswatch reports which folders of a library changed, from kernel events or from a poll where there are none
package fswatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type Root struct {
	Library     uuid.UUID
	LibraryType string
	Path        string
}

type Mode string

const (
	Starting    Mode = "starting"
	Events      Mode = "events"
	Poll        Mode = "poll"
	Unavailable Mode = "unavailable"
)

const (
	ReasonNetwork       = "network"
	ReasonWatchLimit    = "watch_limit"
	ReasonInstanceLimit = "instance_limit"
	ReasonWatchDenied   = "watch_denied"
	ReasonUnsupported   = "unsupported"
	ReasonNotifyFailed  = "notify_failed"
	ReasonUnreachable   = "unreachable"
)

// FS names the file system a network poll was chosen for, and Needed is the watch limit that would let a limited root use events
type State struct {
	Library uuid.UUID
	Path    string
	Mode    Mode
	Reason  string
	FS      string
	Folders int
	Needed  int
}

// Changed gets the absolute top-level folders that settled and the time of their last change, and no folders when the whole library has to be scanned
type Options struct {
	Changed      func(library uuid.UUID, folders []string, changedAt time.Time)
	StateChanged func()
	Logf         func(level, format string, args ...any)
}

var (
	settleQuiet    = time.Minute
	pollSettle     = 2 * time.Minute
	rootCheckEvery = 5 * time.Minute
	probeTimeout   = 10 * time.Second
	closeWait      = 2 * time.Second
	watchLimit     = systemWatchLimit
	statRoot       = os.Stat
)

const (
	maxFolders     = 64
	sweepCostRatio = 10
)

var errProbeTimeout = errors.New("the folder did not answer in time")

type Watcher struct {
	opts      Options
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	runners   map[string]*runner
	notify    notifier
	notifyErr error
	held      int
	pollEvery atomic.Int64
	settle    *settler
	walks     chan struct{}
	closed    bool
}

func New(opts Options) *Watcher {
	if opts.Logf == nil {
		opts.Logf = func(string, string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watcher{
		opts:    opts,
		ctx:     ctx,
		cancel:  cancel,
		runners: map[string]*runner{},
		settle:  newSettler(settleQuiet),
		walks:   make(chan struct{}, 2),
	}
	w.pollEvery.Store(int64(5 * time.Minute))
	w.wg.Go(func() {
		w.settle.run(ctx, w.request)
	})
	return w
}

func rootKey(root Root) string {
	return root.Library.String() + "|" + filepath.Clean(root.Path)
}

// Roots not listed any more stop, new ones start, and a changed interval reaches the polled roots at once
func (w *Watcher) Update(roots []Root, pollEvery time.Duration) {
	if pollEvery <= 0 {
		pollEvery = 5 * time.Minute
	}
	intervalChanged := w.pollEvery.Swap(int64(pollEvery)) != int64(pollEvery)
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	wanted := map[string]Root{}
	for _, root := range roots {
		root.Path = filepath.Clean(root.Path)
		wanted[rootKey(root)] = root
	}
	var stopped []*runner
	for key, r := range w.runners {
		if _, keep := wanted[key]; !keep {
			stopped = append(stopped, r)
			delete(w.runners, key)
		} else if intervalChanged {
			r.signal()
		}
	}
	var started []*runner
	for key, root := range wanted {
		if _, running := w.runners[key]; running {
			continue
		}
		r := newRunner(w, root)
		w.runners[key] = r
		started = append(started, r)
	}
	w.mu.Unlock()

	for _, r := range stopped {
		r.cancel()
	}
	for _, r := range started {
		w.wg.Go(func() {
			r.run()
		})
	}
	if len(stopped) > 0 || len(started) > 0 {
		w.stateChanged()
	}
}

func (w *Watcher) States() []State {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	states := make([]State, 0, len(w.runners))
	for _, r := range w.runners {
		states = append(states, r.state)
	}
	sort.Slice(states, func(i, j int) bool {
		if states[i].Library != states[j].Library {
			return states[i].Library.String() < states[j].Library.String()
		}
		return states[i].Path < states[j].Path
	})
	return states
}

// Waits closeWait at most, since a walk stuck on a hard network mount only returns when the mount answers
func (w *Watcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	runners := w.runners
	w.runners = map[string]*runner{}
	n := w.notify
	w.mu.Unlock()

	w.cancel()
	for _, r := range runners {
		r.cancel()
	}
	if n != nil {
		_ = n.close()
	}
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
}

func (w *Watcher) stateChanged() {
	if w.opts.StateChanged != nil && w.ctx.Err() == nil {
		w.opts.StateChanged()
	}
}

// Nil folders ask for the whole library, and so does a batch too large to be worth listing
func (w *Watcher) request(library uuid.UUID, folders []string, changedAt time.Time) {
	if w.ctx.Err() != nil || w.opts.Changed == nil {
		return
	}
	if len(folders) > maxFolders {
		folders = nil
	}
	w.opts.Changed(library, folders, changedAt)
}

// Created on first use, so an install where every root polls never holds an inotify instance
func (w *Watcher) notifier() (notifier, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.notify != nil || w.notifyErr != nil {
		return w.notify, w.notifyErr
	}
	w.notify, w.notifyErr = newNotifier(w.ctx, &w.wg, w.handle, w.overflow, w.notifyFailed)
	return w.notify, w.notifyErr
}

func (w *Watcher) overflow(rootPath string) {
	w.mu.Lock()
	var libraries []uuid.UUID
	for _, r := range w.runners {
		if r.state.Mode == Events && (rootPath == "" || r.root.Path == rootPath) {
			libraries = append(libraries, r.root.Library)
		}
	}
	w.mu.Unlock()
	w.opts.Logf("warn", "Change notifications overflowed, scanning the affected libraries in full")
	now := time.Now()
	for _, library := range libraries {
		w.settle.touch(library, "", "", now)
	}
}

func (w *Watcher) notifyFailed(rootPath string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.runners {
		if r.root.Path == rootPath {
			r.fallback(ReasonNotifyFailed, "", 0)
			w.opts.Logf("warn", "Change notifications for %s stopped, its folders are compared on a schedule instead: %v", rootPath, err)
		}
	}
}

// Runs on the notifier goroutine, so it only records and queues and leaves walking and watching to the root runner
func (w *Watcher) handle(c change) {
	var info os.FileInfo
	if c.op == opCreated {
		info, _ = os.Stat(c.path)
	}
	w.mu.Lock()
	r := w.ownerOf(c.path)
	if r == nil {
		w.mu.Unlock()
		return
	}
	root := r.root
	isDir := info != nil && info.IsDir()
	known := r.folders[c.path]
	if hasPrunedParent(root, c.path) || (isDir && prunedDir(root.LibraryType, filepath.Base(c.path))) {
		w.mu.Unlock()
		return
	}
	file := ""
	switch {
	case isDir:
		r.newDirs[c.path] = true
		r.signal()
	case known && (c.op == opRemoved || c.op == opRenamed):
		r.goneDirs[c.path] = true
		r.signal()
		isDir = true
	case countsAsMedia(root.LibraryType, filepath.Base(c.path)):
		file = c.path
	default:
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	folder, inRoot := unitOf(root.Path, c.path, isDir)
	if !inRoot {
		return
	}
	w.settle.touch(root.Library, folder, file, time.Now())
}

func (w *Watcher) ownerOf(path string) *runner {
	var owner *runner
	for _, r := range w.runners {
		if r.state.Mode != Events || !within(r.root.Path, path) {
			continue
		}
		if owner == nil || len(r.root.Path) > len(owner.root.Path) {
			owner = r
		}
	}
	return owner
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasPrunedParent(root Root, path string) bool {
	rel, err := filepath.Rel(root.Path, filepath.Dir(path))
	if err != nil || rel == "." {
		return false
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if prunedDir(root.LibraryType, part) {
			return true
		}
	}
	return false
}

// Probes with a deadline, since a stat on a hard mount whose server went away blocks until it returns
func statWithin(ctx context.Context, path string) (os.FileInfo, error) {
	type result struct {
		info os.FileInfo
		err  error
	}
	ch := make(chan result, 1)
	stat := statRoot
	go func() {
		info, err := stat(path)
		ch <- result{info, err}
	}()
	timer := time.NewTimer(probeTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.info, res.err
	case <-timer.C:
		return nil, errProbeTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *Watcher) acquireWalk(ctx context.Context) bool {
	select {
	case w.walks <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (w *Watcher) releaseWalk() {
	<-w.walks
}

func nextPow2(n int) int {
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}
