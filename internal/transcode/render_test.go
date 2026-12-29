// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admission, deduplication and cancellation of background renders under overload

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/workgroup"
)

func TestRenderAdmissionPressureDoesNotMarkContentAsFailed(t *testing.T) {
	base := t.TempDir()
	spec := renderSpec{
		ctx: context.Background(), key: "busy", baseDir: base, timeout: time.Minute,
		limiter: workgroup.NewLimiter(1), ready: func() bool { return false },
		artifactPath: func() string { return filepath.Join(base, "video.mp4") },
		generate:     func(context.Context) error { return fmt.Errorf("admission: %w", ffmpegrun.ErrBusy) },
	}
	if err := startRender(spec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !renderGate.Wait(ctx) {
		t.Fatal("busy render did not finish")
	}
	if _, err := os.Stat(filepath.Join(DownloadDir(base), spec.key+".failed")); !os.IsNotExist(err) {
		t.Fatalf("busy render wrote a content failure marker: %v", err)
	}
}

// Without a failure marker the status endpoint answers "none" and the client prepares the timed-out render all over again
func TestQueuedRenderRecordsItsTimeoutAndNotItsCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint("cancelled=", cancelled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := t.TempDir()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				limit := workgroup.NewLimiter(1)
				spec := renderSpec{
					ctx: ctx, key: "holder", baseDir: base, timeout: time.Hour, limiter: limit,
					ready:        func() bool { return false },
					artifactPath: func() string { return "" },
					generate:     func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				}
				if err := startRender(spec); err != nil {
					t.Fatalf("the holding render was refused: %v", err)
				}
				synctest.Wait()

				queued := spec
				queued.key = "queued"
				queued.timeout = time.Minute
				if err := startRender(queued); err != nil {
					t.Fatalf("the queued render was refused: %v", err)
				}
				if cancelled {
					cancelRenderForKey(queued.key)
				}
				time.Sleep(queued.timeout + time.Second)
				synctest.Wait()

				// The marker's own mtime is wall-clock, so its presence is what this can assert inside a fake clock
				_, err := os.Stat(filepath.Join(DownloadDir(base), queued.key+".failed"))
				if cancelled && err == nil {
					t.Error("a cancelled render was marked as failed")
				}
				if !cancelled && err != nil {
					t.Errorf("a render that ran out its queue deadline left no failure marker: %v", err)
				}
				cancel()
				synctest.Wait()
				if !renderGate.Wait(context.Background()) {
					t.Fatal("renders did not drain")
				}
			})
		})
	}
}

func TestRenderRegistryKeepsAShareForOtherUsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		spec := renderSpec{
			ctx: ctx, userID: "heavy", baseDir: t.TempDir(), timeout: time.Hour,
			limiter:      workgroup.NewLimiter(1),
			ready:        func() bool { return false },
			artifactPath: func() string { return "" },
			generate:     func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		}
		for i := range maxRendersPerUser {
			job := spec
			job.key = fmt.Sprintf("heavy-%d", i)
			if err := startRender(job); err != nil {
				t.Fatalf("render %d of one account was refused: %v", i, err)
			}
		}
		over := spec
		over.key = "heavy-extra"
		if err := startRender(over); !errors.Is(err, ffmpegrun.ErrBusy) {
			t.Errorf("an account past its share got %v, want the busy error", err)
		}
		other := spec
		other.key = "light-0"
		other.userID = "light"
		if err := startRender(other); err != nil {
			t.Errorf("another account was refused while the registry had room: %v", err)
		}

		cancel()
		synctest.Wait()
		if !renderGate.Wait(context.Background()) {
			t.Fatal("renders did not drain")
		}
	})
}

func TestRenderQueueBoundsConcurrentRequestsAndReusesCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		limit := workgroup.NewLimiter(1)
		var generated atomic.Int32
		spec := renderSpec{
			ctx: ctx, timeout: time.Hour, limiter: limit, baseDir: t.TempDir(),
			ready:        func() bool { return false },
			artifactPath: func() string { return "" },
			generate:     func(ctx context.Context) error { generated.Add(1); <-ctx.Done(); return ctx.Err() },
		}
		var accepted atomic.Int32
		var wg sync.WaitGroup
		for i := range 2 * maxPendingRenders {
			wg.Go(func() {
				job := spec
				job.key = fmt.Sprintf("queue-%d", i)
				// One account per render, or the per-user share and not the registry would be what bounds this
				job.userID = fmt.Sprintf("user-%d", i)
				if err := startRender(job); err == nil {
					accepted.Add(1)
				} else if !errors.Is(err, ffmpegrun.ErrBusy) {
					t.Errorf("admission: %v", err)
				}
			})
		}
		wg.Wait()
		synctest.Wait()
		if got := accepted.Load(); got != maxPendingRenders {
			t.Errorf("admitted %d unique renders, want %d", got, maxPendingRenders)
		}
		if got := generated.Load(); got != 1 {
			t.Errorf("running %d renders, want 1", got)
		}
		downloads.mu.Lock()
		var duplicate string
		for key := range downloads.running {
			duplicate = key
			break
		}
		downloads.mu.Unlock()
		spec.key = duplicate
		if err := startRender(spec); err != nil {
			t.Errorf("duplicate refused at capacity: %v", err)
		}
		spec.key = "overflow"
		if err := startRender(spec); !errors.Is(err, ffmpegrun.ErrBusy) {
			t.Errorf("overflow: %v", err)
		}
		if renderInProgressForKey(spec.key) {
			t.Error("rejected render was registered")
		}
		if retry := renderRetryAfterForKey(spec.baseDir, spec.key); retry != 0 {
			t.Error("overload marked a render failure")
		}
		spec.ready = func() bool { return true }
		if err := startRender(spec); err != nil {
			t.Errorf("cached render refused at capacity: %v", err)
		}

		cancel()
		synctest.Wait()
		if !renderGate.Wait(context.Background()) {
			t.Fatal("renders did not drain")
		}
		downloads.mu.Lock()
		remaining := len(downloads.running) + len(downloads.cancels)
		downloads.mu.Unlock()
		if remaining != 0 {
			t.Errorf("leaked entries %d", remaining)
		}
		probeCtx, stop := context.WithTimeout(context.Background(), time.Second)
		if err := limit.Acquire(probeCtx); err != nil {
			t.Fatal("render retained capacity after drain", err)
		}
		limit.Release()
		stop()
		if got := generated.Load(); got != 1 {
			t.Errorf("cancelled queue started extra renders: %d", got)
		}

		spec.ready = func() bool { return false }
		if err := startRender(spec); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled caller: %v", err)
		}
		freshCtx, freshCancel := context.WithCancel(context.Background())
		defer freshCancel()
		spec.ctx = freshCtx
		if err := startRender(spec); err != nil {
			t.Fatalf("capacity not reusable: %v", err)
		}
		synctest.Wait()
		if got := generated.Load(); got != 2 {
			t.Errorf("replacement did not run: %d", got)
		}
		freshCancel()
		synctest.Wait()
	})
}
