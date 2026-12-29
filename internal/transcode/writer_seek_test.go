// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the relaunch decision a seek makes, where two requests wait on one writer for segments far apart

package transcode

import (
	"context"
	"testing"
	"time"
)

func newSeekTestWriter(t *testing.T, startSeg int) *variantWriter {
	t.Helper()
	manager := &Manager{cfg: ManagerConfig{SeekThreshold: 20, FFmpegPath: "/nonexistent/ffmpeg"}}
	manager.ctx, manager.cancel = context.WithCancel(context.Background())
	t.Cleanup(manager.cancel)
	sess := &Session{ID: "seek-test", manager: manager, SegmentCount: 500, Remux: true}
	sess.ctx, sess.cancel = context.WithCancel(manager.ctx)
	return &variantWriter{
		sess:            sess,
		dir:             t.TempDir(),
		audio:           &AudioRendition{},
		landingInFlight: map[int]bool{},
		running:         true,
		startSeg:        startSeg,
		produced:        startSeg - 1,
		lastLaunch:      time.Now(),
	}
}

// Seeks leave one request behind the encoder and one far ahead, and neither may relaunch the writer over the other
func TestSeekDoesNotRelaunchOverAYoungEncoder(t *testing.T) {
	// The encoder is producing for segment 129, and the request for 26 polls
	w := newSeekTestWriter(t, 129)

	if err := w.ensureRunningFor(26); err != nil {
		t.Fatalf("a poll for an already-passed segment returned an error: %v", err)
	}
	w.mu.Lock()
	startSeg, running := w.startSeg, w.running
	w.mu.Unlock()
	if startSeg != 129 || !running {
		t.Fatalf("the young encoder was relaunched: startSeg=%d running=%v, want 129 and true", startSeg, running)
	}

	if err := w.ensureRunningFor(400); err != nil {
		t.Fatalf("a poll for a far segment returned an error: %v", err)
	}
	w.mu.Lock()
	startSeg, running = w.startSeg, w.running
	w.mu.Unlock()
	if startSeg != 129 || !running {
		t.Fatalf("a far-ahead poll relaunched the young encoder: startSeg=%d running=%v", startSeg, running)
	}
}

// The grace only protects a fresh encoder, so once it had time for its first segment a request it cannot serve takes over
func TestSeekTakesOverAnAgedEncoder(t *testing.T) {
	w := newSeekTestWriter(t, 129)
	w.lastLaunch = time.Now().Add(-2 * launchGrace)

	// The launch fails on the missing binary, which proves it was attempted rather than skipped
	if err := w.ensureRunningFor(26); err == nil {
		t.Fatal("an aged encoder was not taken over by the waiting request")
	}
	w.mu.Lock()
	running := w.running
	w.mu.Unlock()
	if running {
		t.Error("the writer still reports running after a failed relaunch")
	}
}

func TestResumeIsReassertedWhileOutrun(t *testing.T) {
	w := newSeekTestWriter(t, 0)
	pipe := &countingWriter{}
	w.stdin = pipe
	w.paused = true
	w.produced = 5

	w.mu.Lock()
	w.resumeIfOutrunLocked(9)
	w.mu.Unlock()
	if pipe.writes != 1 {
		t.Fatalf("the first resume wrote %d times, want 1", pipe.writes)
	}

	// Immediately after, the flag is clear and the resume is not repeated
	w.mu.Lock()
	w.resumeIfOutrunLocked(9)
	w.mu.Unlock()
	if pipe.writes != 1 {
		t.Fatalf("the resume was repeated too soon, %d writes", pipe.writes)
	}

	// Once the encoder has had a tick to act and still has not produced, the request re-asserts it
	w.mu.Lock()
	w.lastResume = time.Now().Add(-2 * throttleTick)
	w.resumeIfOutrunLocked(9)
	w.mu.Unlock()
	if pipe.writes != 2 {
		t.Fatalf("a still-outrun request did not re-assert the resume, %d writes", pipe.writes)
	}
}

type countingWriter struct{ writes int }

func (c *countingWriter) Write(p []byte) (int, error) { c.writes++; return len(p), nil }
func (c *countingWriter) Close() error                { return nil }

func TestPaceWatcherLeavesARealtimeEncoderAlone(t *testing.T) {
	w := newSeekTestWriter(t, 0)
	w.audio = nil
	w.sess.Remux = false
	w.usedHW = false
	w.sess.SegmentDuration = 4
	w.sess.manager.cfg.AheadLow = 10

	w.produced = 11
	w.served = 12
	w.paceProduced = 2
	w.paceAt = time.Now().Add(-32 * time.Second)

	w.mu.Lock()
	w.watchPaceLocked()
	w.mu.Unlock()

	if step := w.sess.presetStep.Load(); step != 0 {
		t.Errorf("a writer at realtime was downgraded %d steps", step)
	}
}

func TestPaceWatcherIgnoresAnIdleClient(t *testing.T) {
	w := newSeekTestWriter(t, 0)
	w.audio = nil
	w.sess.Remux = false
	w.usedHW = false
	w.sess.SegmentDuration = 4

	// Nothing produced in a whole window, but the client has not asked past what exists
	w.produced = 5
	w.served = 3
	w.paceProduced = 5
	w.paceAt = time.Now().Add(-60 * time.Second)

	w.mu.Lock()
	w.watchPaceLocked()
	w.mu.Unlock()

	if step := w.sess.presetStep.Load(); step != 0 {
		t.Error("an idle client was read as a slow encoder")
	}
}

// Hardware writers falling behind are the hardware ladder's problem, not the software preset's
func TestPaceWatcherSkipsHardware(t *testing.T) {
	w := newSeekTestWriter(t, 0)
	w.audio = nil
	w.sess.Remux = false
	w.usedHW = true
	w.sess.SegmentDuration = 4
	w.produced = 1
	w.served = 20
	w.paceProduced = 1
	w.paceAt = time.Now().Add(-60 * time.Second)

	w.mu.Lock()
	w.watchPaceLocked()
	w.mu.Unlock()

	if step := w.sess.presetStep.Load(); step != 0 {
		t.Error("a hardware writer was downgraded through the software preset")
	}
}

// The pace window must never span a throttle pause, or a viewer back from a two-minute pause meets a downgraded encoder
func TestPauseResetsThePaceWindow(t *testing.T) {
	w := newSeekTestWriter(t, 0)
	w.paceAt = time.Now().Add(-5 * time.Minute)
	w.paceProduced = 0
	w.produced = 3

	w.mu.Lock()
	w.resetPaceLocked()
	w.mu.Unlock()

	if time.Since(w.paceAt) > time.Second {
		t.Error("the pace window kept its old start after a reset")
	}
	if w.paceProduced != w.produced {
		t.Errorf("the pace baseline is %d, want the current produced count %d", w.paceProduced, w.produced)
	}
}
