// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Background render lifecycle the offline downloads share, registered up front so a second request joins instead of starting another ffmpeg

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/workgroup"
)

// Renders outlive the playback session that asked for them, so no manager owns them and shutdown waits on this gate
var renderGate = &workgroup.Gate{}

// Bounds running and waiting audio/video renders together, before allocating a worker
const maxPendingRenders = 64

// One client queueing a season of downloads must still leave room for another user's audio variant
const maxRendersPerUser = maxPendingRenders / 4

// ctx must not be a request's context, or closing the tab kills the download
type renderSpec struct {
	ctx           context.Context
	key           string
	userID        string
	baseDir       string
	label         string
	timeout       time.Duration
	maxCacheBytes int64
	limiter       *workgroup.Limiter
	ready         func() bool
	artifactPath  func() string
	generate      func(ctx context.Context) error
}

// Full queue refuses new keys but still joins work already registered
func startRender(spec renderSpec) error {
	if spec.ready() {
		return nil
	}
	if err := spec.ctx.Err(); err != nil {
		return err
	}
	if !renderGate.Enter() {
		return ErrManagerClosed
	}
	// Cancellable from the moment it is registered, or an abandoned render would hold a slot for its full duration
	ctx, cancel := context.WithTimeout(spec.ctx, spec.timeout)

	downloads.mu.Lock()
	if downloads.running[spec.key] {
		downloads.mu.Unlock()
		cancel()
		renderGate.Leave()
		return nil
	}
	if len(downloads.running) >= maxPendingRenders || rendersOfLocked(spec.userID) >= maxRendersPerUser {
		downloads.mu.Unlock()
		cancel()
		renderGate.Leave()
		return ffmpegrun.ErrBusy
	}
	downloads.running[spec.key] = true
	downloads.owners[spec.key] = spec.userID
	downloads.cancels[spec.key] = cancel
	downloads.mu.Unlock()

	go func() {
		defer renderGate.Leave()
		defer cancel()
		defer func() {
			downloads.mu.Lock()
			delete(downloads.running, spec.key)
			delete(downloads.owners, spec.key)
			delete(downloads.cancels, spec.key)
			downloads.mu.Unlock()
		}()

		if err := spec.limiter.Acquire(ctx); err != nil {
			spec.abandonQueued(err)
			return
		}
		defer spec.limiter.Release()

		// Parent cancellation can release a slot before cancellation reaches every queued child
		if err := ctx.Err(); err != nil {
			spec.abandonQueued(err)
			return
		}
		if err := spec.ctx.Err(); err != nil {
			spec.abandonQueued(err)
			return
		}
		if spec.ready() {
			return
		}

		if err := spec.generate(ctx); err != nil {
			_ = os.Remove(spec.artifactPath() + ".part")
			// Cancellation and admission pressure say nothing about the source
			if ctx.Err() == nil && !errors.Is(err, ffmpegrun.ErrBusy) && !errors.Is(err, errRenderSourceChanged) {
				spec.fail(err)
			} else {
				logbuffer.Logf("info", "downloads", "%s render deferred or cancelled key=%s", spec.label, spec.key)
			}
		} else if err := spec.settleCache(); err != nil {
			spec.fail(err)
		}
		_ = os.Remove(filepath.Join(DownloadDir(spec.baseDir), spec.key+".progress"))
	}()
	return nil
}

func rendersOfLocked(userID string) int {
	count := 0
	for _, owner := range downloads.owners {
		if owner == userID {
			count++
		}
	}
	return count
}

// The failure marker makes the status endpoint report a back-off instead of the client asking for the same render forever
func (spec renderSpec) fail(err error) {
	// Alert alone stores, echoes and pushes this, so a second log line would double it
	logbuffer.AlertCoded("error", "downloads", fmt.Sprintf("%s render failed (%s): %v", spec.label, spec.key, err), "alerts.downloadFailed", nil)
	markDownloadFailed(spec.baseDir, spec.key)
}

// Running out of its own deadline while queued is a failure to the client, while a cancel is what the client asked for
func (spec renderSpec) abandonQueued(err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		spec.fail(err)
		return
	}
	logbuffer.Logf("info", "downloads", "%s render cancelled while queued key=%s", spec.label, spec.key)
}

// Any file larger than the whole cache is dropped, or it would push out everything else
func (spec renderSpec) settleCache() error {
	path := spec.artifactPath()
	if info, err := os.Stat(path); err == nil && spec.maxCacheBytes > 0 && info.Size() > spec.maxCacheBytes {
		_ = os.Remove(path)
		_ = os.Remove(path + ".source")
		return fmt.Errorf("the finished file is %.1f GB and the download cache holds %.1f GB",
			float64(info.Size())/1e9, float64(spec.maxCacheBytes)/1e9)
	}
	PruneDownloadCache(spec.baseDir, spec.maxCacheBytes)
	return nil
}
