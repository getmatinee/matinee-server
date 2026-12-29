// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One library root, armed for kernel events or polled, and armed again after an outage, a remount or a watch shortage

package fswatch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Fields other than root and the channels are guarded by the watcher mutex
type runner struct {
	w        *Watcher
	root     Root
	ctx      context.Context
	cancel   context.CancelFunc
	wake     chan struct{}
	state    State
	folders  map[string]bool
	newDirs  map[string]bool
	goneDirs map[string]bool
	forced   State
	armed    os.FileInfo
}

func newRunner(w *Watcher, root Root) *runner {
	ctx, cancel := context.WithCancel(w.ctx)
	return &runner{
		w:        w,
		root:     root,
		ctx:      ctx,
		cancel:   cancel,
		wake:     make(chan struct{}, 1),
		state:    State{Library: root.Library, Path: root.Path, Mode: Starting},
		folders:  map[string]bool{},
		newDirs:  map[string]bool{},
		goneDirs: map[string]bool{},
	}
}

func (r *runner) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Called with the watcher mutex held. The runner leaves events at its next wake and stays on the poll until it is armed anew
func (r *runner) fallback(reason, fsName string, needed int) {
	r.forced = State{Mode: Poll, Reason: reason, FS: fsName, Needed: needed}
	r.signal()
}

func (r *runner) setState(s State) {
	r.w.mu.Lock()
	s.Library, s.Path = r.root.Library, r.root.Path
	changed := s != r.state
	r.state = s
	r.w.mu.Unlock()
	if changed {
		r.w.stateChanged()
	}
}

func (r *runner) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *runner) run() {
	down := false
	for r.ctx.Err() == nil {
		info, err := statWithin(r.ctx, r.root.Path)
		if r.ctx.Err() != nil {
			return
		}
		if err != nil || !info.IsDir() {
			if !down {
				r.w.opts.Logf("warn", "Library folder %s is not reachable, change detection tries again every 5 minutes", r.root.Path)
			}
			r.setState(State{Mode: Unavailable, Reason: ReasonUnreachable})
			down = true
			if !r.sleep(rootCheckEvery) {
				return
			}
			continue
		}
		// Nothing reported the changes made while the folder was away, so all of it is scanned
		if down {
			r.w.request(r.root.Library, nil, time.Now())
			down = false
		}
		r.armed = info
		again := false
		if r.armEvents() {
			again = r.followEvents()
		} else {
			again = r.poll()
		}
		if !again {
			return
		}
	}
}

// Reports whether kernel events cover the root, and otherwise leaves the reason it is polled in its state
func (r *runner) armEvents() bool {
	r.w.mu.Lock()
	forced := r.forced
	r.w.mu.Unlock()
	if forced.Mode == Poll {
		r.setState(forced)
		return false
	}
	if fsName := networkFS(r.root.Path); fsName != "" {
		r.setState(State{Mode: Poll, Reason: ReasonNetwork, FS: fsName})
		return false
	}
	if !r.w.acquireWalk(r.ctx) {
		return false
	}
	folders, nested := walkFolders(r.ctx, r.root)
	r.w.releaseWalk()
	if r.ctx.Err() != nil {
		return false
	}
	if nested != "" {
		r.setState(State{Mode: Poll, Reason: ReasonNetwork, FS: nested})
		return false
	}
	n, err := r.w.notifier()
	if err != nil {
		reason := ReasonUnsupported
		if !errors.Is(err, errUnsupported) {
			reason, _ = limitReason(err)
			r.w.opts.Logf("debug", "Change notifications are not available, library folders are compared on a schedule instead: %v", err)
		}
		r.setState(State{Mode: Poll, Reason: reason})
		return false
	}
	if n.recursive() {
		if err := n.add(r.root.Path); err != nil {
			reason, _ := limitReason(err)
			r.setState(State{Mode: Poll, Reason: reason})
			return false
		}
		r.w.mu.Lock()
		for _, dir := range folders {
			r.folders[dir] = true
		}
		r.w.mu.Unlock()
		r.setState(State{Mode: Events, Folders: len(folders)})
		return true
	}
	if reason, needed, ok := r.addWatches(n, folders); !ok {
		r.disarm()
		r.logFallback(reason, needed)
		r.setState(State{Mode: Poll, Reason: reason, Needed: needed})
		return false
	}
	r.w.mu.Lock()
	count := len(r.folders)
	r.w.mu.Unlock()
	r.setState(State{Mode: Events, Folders: count})
	return true
}

// Watch shortages reach the admin as a problem with its own log line, so only the other causes are logged as warnings here
func (r *runner) logFallback(reason string, needed int) {
	switch reason {
	case ReasonWatchLimit:
		r.w.opts.Logf("debug", "Library folder %s needs more file watches than fs.inotify.max_user_watches leaves, its folders are compared on a schedule instead. A limit of %d would cover it", r.root.Path, needed)
	case ReasonInstanceLimit:
		r.w.opts.Logf("debug", "The system allows too few inotify instances, library folders are compared on a schedule instead")
	default:
		r.w.opts.Logf("warn", "Library folder %s cannot be watched, its folders are compared on a schedule instead", r.root.Path)
	}
}

// Every watch added is recorded even on failure, so the caller's disarm removes the root's watches all at once
func (r *runner) addWatches(n notifier, folders []string) (string, int, bool) {
	r.w.mu.Lock()
	var fresh []string
	for _, dir := range folders {
		if !r.folders[dir] {
			fresh = append(fresh, dir)
		}
	}
	// Other processes of the same user share the limit, so a tenth of it stays free for them
	if limit := watchLimit(); limit > 0 && r.w.held+len(fresh) > limit*9/10 {
		needed := nextPow2(2 * (r.w.held + len(fresh)))
		r.w.mu.Unlock()
		return ReasonWatchLimit, needed, false
	}
	r.w.mu.Unlock()
	var added []string
	failure := ""
	needed := 0
	for _, dir := range fresh {
		if err := n.add(dir); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			failure, _ = limitReason(err)
			break
		}
		added = append(added, dir)
	}
	r.w.mu.Lock()
	for _, dir := range added {
		r.folders[dir] = true
	}
	r.w.held += len(added)
	if failure == ReasonWatchLimit {
		needed = nextPow2(2 * (r.w.held + len(fresh) - len(added)))
	}
	r.w.mu.Unlock()
	return failure, needed, failure == ""
}

func (r *runner) disarm() {
	r.w.mu.Lock()
	folders := r.folders
	r.folders = map[string]bool{}
	r.newDirs = map[string]bool{}
	r.goneDirs = map[string]bool{}
	n := r.w.notify
	recursive := n != nil && n.recursive()
	if !recursive {
		r.w.held -= len(folders)
	}
	r.w.mu.Unlock()
	if n == nil {
		return
	}
	if recursive {
		n.remove(r.root.Path)
		return
	}
	for dir := range folders {
		n.remove(dir)
	}
}

// Reports whether the root has to be armed again, after it went away, was remounted or ran out of watches
func (r *runner) followEvents() bool {
	defer r.disarm()
	ticker := time.NewTicker(rootCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return false
		case <-r.wake:
			r.w.mu.Lock()
			forced := r.forced.Mode == Poll
			added, gone := r.newDirs, r.goneDirs
			r.newDirs, r.goneDirs = map[string]bool{}, map[string]bool{}
			r.w.mu.Unlock()
			if forced {
				return true
			}
			r.dropFolders(gone)
			if !r.watchNewDirs(added) {
				return true
			}
		case <-ticker.C:
			info, err := statWithin(r.ctx, r.root.Path)
			if r.ctx.Err() != nil {
				return false
			}
			if err != nil {
				return true
			}
			// Mounting a share over the folder the watches sit on hides every change behind them
			if !os.SameFile(r.armed, info) {
				r.w.request(r.root.Library, nil, time.Now())
				return true
			}
		}
	}
}

func (r *runner) dropFolders(gone map[string]bool) {
	if len(gone) == 0 {
		return
	}
	r.w.mu.Lock()
	var removed []string
	for dir := range gone {
		for folder := range r.folders {
			if folder == dir || strings.HasPrefix(folder, dir+string(filepath.Separator)) {
				delete(r.folders, folder)
				removed = append(removed, folder)
			}
		}
	}
	n := r.w.notify
	recursive := n != nil && n.recursive()
	if !recursive {
		r.w.held -= len(removed)
	}
	r.state.Folders = len(r.folders)
	r.w.mu.Unlock()
	if n == nil || recursive {
		return
	}
	for _, dir := range removed {
		n.remove(dir)
	}
}

func (r *runner) watchNewDirs(dirs map[string]bool) bool {
	if len(dirs) == 0 {
		return true
	}
	r.w.mu.Lock()
	n := r.w.notify
	r.w.mu.Unlock()
	if n == nil {
		return true
	}
	for dir := range dirs {
		if !r.w.acquireWalk(r.ctx) {
			return true
		}
		folders, nested := walkFolders(r.ctx, Root{Library: r.root.Library, LibraryType: r.root.LibraryType, Path: dir})
		r.w.releaseWalk()
		if nested != "" {
			r.w.mu.Lock()
			r.fallback(ReasonNetwork, nested, 0)
			r.w.mu.Unlock()
			return false
		}
		if n.recursive() {
			r.w.mu.Lock()
			for _, folder := range folders {
				r.folders[folder] = true
			}
			r.state.Folders = len(r.folders)
			r.w.mu.Unlock()
			continue
		}
		if reason, needed, ok := r.addWatches(n, folders); !ok {
			r.logFallback(reason, needed)
			r.w.mu.Lock()
			r.fallback(reason, "", needed)
			r.w.mu.Unlock()
			return false
		}
		r.w.mu.Lock()
		r.state.Folders = len(r.folders)
		r.w.mu.Unlock()
	}
	return true
}

func (r *runner) interval() time.Duration {
	return time.Duration(r.w.pollEvery.Load())
}

// Reports whether the root has to be armed again. A full sweep never follows the last one sooner than ten times its own duration
func (r *runner) poll() bool {
	if !r.w.acquireWalk(r.ctx) {
		return false
	}
	p, err := newPoller(r.ctx, r.root)
	r.w.releaseWalk()
	if r.ctx.Err() != nil {
		return false
	}
	if err != nil {
		return true
	}
	r.w.mu.Lock()
	state := r.state
	r.w.mu.Unlock()
	state.Folders = len(p.folders)
	r.setState(state)

	lastFull := time.Now()
	logged := -1
	var cost time.Duration
	nextFull := func() time.Time {
		return lastFull.Add(max(r.interval(), sweepCostRatio*cost))
	}
	for {
		wakeAt := nextFull()
		if p.unsettled() {
			if settleAt := p.changedAt.Add(pollSettle); settleAt.Before(wakeAt) {
				wakeAt = settleAt
			}
		}
		timer := time.NewTimer(time.Until(wakeAt))
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return false
		case <-r.wake:
			timer.Stop()
			continue
		case <-timer.C:
		}

		info, err := statWithin(r.ctx, r.root.Path)
		if r.ctx.Err() != nil {
			return false
		}
		if err != nil || !info.IsDir() {
			return true
		}
		if !os.SameFile(r.armed, info) {
			r.w.request(r.root.Library, nil, time.Now())
			return true
		}
		full := !time.Now().Before(nextFull())
		if !r.w.acquireWalk(r.ctx) {
			return false
		}
		started := time.Now()
		folders, whole, err := p.sweep(r.ctx, full)
		r.w.releaseWalk()
		if r.ctx.Err() != nil {
			return false
		}
		if err != nil {
			return true
		}
		if full {
			cost = time.Since(started)
			lastFull = time.Now()
			if len(p.folders) != logged {
				logged = len(p.folders)
				r.w.opts.Logf("debug", "Compared %d folders of %s in %s", logged, r.root.Path, cost.Round(time.Millisecond))
			}
		}
		r.w.mu.Lock()
		r.state.Folders = len(p.folders)
		r.w.mu.Unlock()
		switch {
		case whole:
			r.w.request(r.root.Library, nil, p.changedAt)
		case len(folders) > 0:
			r.w.request(r.root.Library, folders, p.changedAt)
		}
	}
}
