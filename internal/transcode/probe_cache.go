// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// In-memory ffprobe result cache so hot paths do not re-run ffprobe for unchanged files

package transcode

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// Validated against size and mtime so a replaced file is re-probed, and concurrent callers share one ffprobe
type probeCache struct {
	mu       sync.Mutex
	entries  *memoCache[string, probeEntry]
	inflight map[string]*probeCall
}

type probeEntry struct {
	info  *MediaInfo
	size  int64
	mtime time.Time
}

type probeCall struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	info    *MediaInfo
	err     error
}

const probeCacheMaxEntries = 1024

var globalProbeCache = &probeCache{
	entries:  newMemoCache[string, probeEntry](probeCacheMaxEntries),
	inflight: make(map[string]*probeCall),
}

// The result is shared between callers, so treat it as read-only
func ProbeCached(ctx context.Context, ffprobePath, filePath string) (*MediaInfo, error) {
	return probeCached(ctx, ffprobePath, filePath, ffmpegrun.Playback)
}

// For scans and sweeps, which wait for each other instead of for viewers
func ProbeInBackground(ctx context.Context, ffprobePath, filePath string) (*MediaInfo, error) {
	return probeCached(ctx, ffprobePath, filePath, ffmpegrun.Scan)
}

func probeCached(ctx context.Context, ffprobePath, filePath string, class ffmpegrun.WorkClass) (*MediaInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stat, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}

	c := globalProbeCache
	if e, ok := c.entries.get(filePath, func(e probeEntry) bool {
		return e.size == stat.Size() && e.mtime.Equal(stat.ModTime())
	}); ok {
		return e.info, nil
	}
	c.mu.Lock()
	call, exists := c.inflight[filePath]
	if !exists {
		if !renderGate.Enter() {
			c.mu.Unlock()
			return nil, ErrManagerClosed
		}
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		call = &probeCall{done: make(chan struct{}), cancel: cancel}
		c.inflight[filePath] = call
		go func() {
			defer renderGate.Leave()
			defer cancel()
			info, err := probeAs(probeCtx, ffprobePath, filePath, class)
			c.mu.Lock()
			if c.inflight[filePath] == call {
				delete(c.inflight, filePath)
				if err == nil && probeCtx.Err() == nil {
					c.entries.put(filePath, probeEntry{info: info, size: stat.Size(), mtime: stat.ModTime()})
				}
			}
			call.info, call.err = info, err
			close(call.done)
			c.mu.Unlock()
		}()
	}
	call.waiters++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		call.waiters--
		if call.waiters == 0 {
			call.cancel()
			if c.inflight[filePath] == call {
				delete(c.inflight, filePath)
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.info, call.err
	}
}
