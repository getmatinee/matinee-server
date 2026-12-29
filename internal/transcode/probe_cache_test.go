// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The cache sits on the hottest path, so a changed file must never be served from it and concurrent callers must share one ffprobe

package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSharedProbeCancellationTracksRemainingCallers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	for _, cancelBoth := range []bool{false, true} {
		t.Run(map[bool]string{false: "one caller", true: "all callers"}[cancelBoth], func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "media")
			bin := filepath.Join(dir, "probe")
			if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nfor file do :; done\nprintf . >> \"$file.started\"\nwhile [ ! -f \"$file.release\" ]; do :; done\nprintf '%s' '{\"format\":{\"duration\":\"10\"},\"streams\":[]}'\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			leader, stopLeader := context.WithCancel(context.Background())
			defer stopLeader()
			follower, stopFollower := context.WithCancel(context.Background())
			defer stopFollower()
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { _, err := ProbeCached(leader, bin, path); first <- err }()
			go func() { _, err := ProbeCached(follower, bin, path); second <- err }()
			deadline := time.Now().Add(2 * time.Second)
			for {
				globalProbeCache.mu.Lock()
				call := globalProbeCache.inflight[path]
				joined := call != nil && call.waiters == 2
				globalProbeCache.mu.Unlock()
				started, err := os.ReadFile(path + ".started")
				if joined && err == nil && len(started) > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("callers did not join the probe")
				}
				time.Sleep(time.Millisecond)
			}
			stopLeader()
			select {
			case err := <-first:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled caller: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("cancelled caller waited for the shared probe")
			}
			if cancelBoth {
				stopFollower()
			} else if err := os.WriteFile(path+".release", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-second:
				if cancelBoth && !errors.Is(err, context.Canceled) || !cancelBoth && err != nil {
					t.Fatalf("remaining caller: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("remaining caller did not finish")
			}
			wait, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if !renderGate.Wait(wait) {
				t.Fatal("probe survived its callers")
			}
			started, err := os.ReadFile(path + ".started")
			if err != nil || string(started) != "." {
				t.Fatalf("expected one probe, got %q: %v", started, err)
			}
		})
	}
}

const testProbeCacheLimit = 4

func newProbeCache() *probeCache {
	return &probeCache{
		entries:  newMemoCache[string, probeEntry](testProbeCacheLimit),
		inflight: make(map[string]*probeCall),
	}
}

func TestProbeEntryValidity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(path, make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	c := newProbeCache()
	info := &MediaInfo{FormatName: "matroska,webm"}
	c.entries.put(path, probeEntry{info: info, size: stat.Size(), mtime: stat.ModTime()})

	valid := func(e probeEntry) bool {
		return e.size == stat.Size() && e.mtime.Equal(stat.ModTime())
	}
	if _, ok := c.entries.get(path, valid); !ok {
		t.Fatal("an entry matching the file on disk was not served")
	}

	// Replaced files keep their path, so size and mtime alone separate a viewer from the previous layout
	if err := os.WriteFile(path, make([]byte, 20), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stillValid := func(e probeEntry) bool {
		return e.size == changed.Size() && e.mtime.Equal(changed.ModTime())
	}
	if _, ok := c.entries.get(path, stillValid); ok {
		t.Fatal("a stale entry was served for a replaced file")
	}
}

// Cancelled leader requests must not poison the waiters, which is why the shared probe runs on a detached context
func TestProbeCallSharesOneResult(t *testing.T) {
	c := newProbeCache()
	call := &probeCall{done: make(chan struct{})}
	c.inflight["path"] = call

	got := make(chan *MediaInfo, 2)
	for range 2 {
		go func() {
			<-call.done
			got <- call.info
		}()
	}
	info := &MediaInfo{FormatName: "mp4"}
	call.info = info
	close(call.done)

	for range 2 {
		select {
		case shared := <-got:
			if shared != info {
				t.Fatal("a waiter received a different result than the leader produced")
			}
		case <-time.After(time.Second):
			t.Fatal("a waiter was never released")
		}
	}
}

func TestProbeCacheIsBounded(t *testing.T) {
	c := newProbeCache()
	const puts = 10
	for i := range puts {
		c.entries.put(string(rune('a'+i)), probeEntry{info: &MediaInfo{}})
	}
	for i := range puts {
		key := string(rune('a' + i))
		_, ok := c.entries.get(key, func(probeEntry) bool { return true })
		if want := i >= puts-testProbeCacheLimit; ok != want {
			t.Errorf("entry %q cached = %t, want %t after %d puts into %d slots", key, ok, want, puts, testProbeCacheLimit)
		}
	}
}
