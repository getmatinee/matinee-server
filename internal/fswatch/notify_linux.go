// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Kernel events on Linux, one inotify watch per folder through a single fsnotify instance

//go:build linux

package fswatch

import (
	"context"
	"errors"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"
)

var addWatch = func(fs *fsnotify.Watcher, dir string) error { return fs.Add(dir) }

type inotify struct {
	fs *fsnotify.Watcher
}

func newNotifier(ctx context.Context, wg *sync.WaitGroup, deliver func(change), overflow func(string), _ func(string, error)) (notifier, error) {
	fs, err := fsnotify.NewBufferedWatcher(4096)
	if err != nil {
		return nil, err
	}
	n := &inotify{fs: fs}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-fs.Events:
				if !ok {
					return
				}
				if op, ok := opOf(event); ok {
					deliver(change{path: event.Name, op: op})
				}
			case err, ok := <-fs.Errors:
				if !ok {
					return
				}
				if errors.Is(err, fsnotify.ErrEventOverflow) {
					overflow("")
				}
			}
		}
	}()
	return n, nil
}

// Attribute changes are left out, since a scan keys on size and time and touch or an xattr write changes neither content
func opOf(event fsnotify.Event) (changeOp, bool) {
	switch {
	case event.Has(fsnotify.Create):
		return opCreated, true
	case event.Has(fsnotify.Remove):
		return opRemoved, true
	case event.Has(fsnotify.Rename):
		return opRenamed, true
	case event.Has(fsnotify.Write):
		return opWritten, true
	}
	return 0, false
}

func (n *inotify) recursive() bool { return false }

func (n *inotify) add(dir string) error { return addWatch(n.fs, dir) }

func (n *inotify) remove(dir string) { _ = n.fs.Remove(dir) }

func (n *inotify) close() error { return n.fs.Close() }

func limitReason(err error) (string, bool) {
	switch {
	case errors.Is(err, unix.ENOSPC):
		return ReasonWatchLimit, true
	case errors.Is(err, unix.EMFILE):
		return ReasonInstanceLimit, true
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return ReasonWatchDenied, true
	}
	return ReasonNotifyFailed, false
}

func stillWriting(string) bool { return false }
