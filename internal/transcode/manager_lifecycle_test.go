// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// What shutdown and the reap loop must guarantee, with hand-built sessions so no ffmpeg or media file is needed

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/workgroup"
)

func TestBurnInSoftwareFallbackAccounting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	m := newTestManager(t)
	m.ffmpegThreads = 2
	m.cfg.MaxLiveWriters = 1
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "writer")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\nread task_signal\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.effCaps.Store(caps(HWNVENC))
	sess := m.newTestSession(t, "bitmap", time.Now())
	sess.Info = &MediaInfo{Streams: []Stream{{CodecType: "video", Width: 640, Height: 360, FrameRate: 25}}}
	sess.Variants = []Variant{{Name: "v0", Height: 180, BitrateKbps: 1000}}
	sess.SegmentDuration, sess.SegmentCount = 4, 10
	sess.burnSubtitle = &burnIn{StreamIndex: 1}
	w := sess.videoWriter(0)
	w.mu.Lock()
	if err := w.launchLocked(0); err != nil {
		w.mu.Unlock()
		t.Fatal(err)
	}
	args := strings.Join(w.lastArgs, " ")
	if w.usedHW || !strings.Contains(args, "-c:v libx264") || !strings.Contains(args, "-filter_complex_threads 2") {
		t.Errorf("software fallback misaccounted: usedHW=%v %s", w.usedHW, args)
	}
	w.stopLocked()
	done := w.done
	w.mu.Unlock()
	if done != nil {
		<-done
	}
	log := filepath.Join(t.TempDir(), "attempts")
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "failing-writer")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\necho attempt >> '"+log+"'\necho fixture-error >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := sess.encodeOneShotVideo(context.Background(), sess.Variants[0], 0, sess.Dir, filepath.Join(sess.Dir, "out.ts"))
	if err == nil || sess.hwFailed.Load() {
		t.Fatalf("a software failure was marked as hardware: %v", err)
	}
	attempts, err := os.ReadFile(log)
	if err != nil || string(attempts) != "attempt\n" {
		t.Fatalf("software was retried as though hardware failed: %q, %v", attempts, err)
	}
}

func TestSlowGPUBurnInSwitchesOnlyItsSessionToSoftware(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	m := newTestManager(t)
	m.ffmpegThreads = 2
	m.cfg.MaxLiveWriters = 1
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "writer")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\nread task_signal\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := caps(HWNVENC, "scale_cuda", "overlay_cuda")
	c.Probe[HWNVENC] = ProbeResult{OK: true, SubtitleOverlay: true}
	m.effCaps.Store(c)
	sess := m.newTestSession(t, "slow-bitmap", time.Now())
	sess.Info = &MediaInfo{Streams: []Stream{{CodecType: "video", Width: 640, Height: 360, FrameRate: 25}}}
	sess.Variants = []Variant{{Name: "v0", Height: 180, BitrateKbps: 1000}}
	sess.SegmentDuration, sess.SegmentCount = 4, 2
	sess.burnSubtitle = &burnIn{StreamIndex: 1}
	w := sess.videoWriter(0)
	w.mu.Lock()
	w.usedHW, w.running = true, true
	w.produced, w.served, w.paceProduced = 0, 1, 0
	w.paceAt = time.Now().Add(-2 * paceWindow)
	w.watchPaceLocked()
	args := strings.Join(w.lastArgs, " ")
	usedHW := w.usedHW
	w.stopLocked()
	done := w.done
	w.mu.Unlock()
	if done != nil {
		<-done
	}
	if !sess.burnPaceFailed.Load() || sess.hardwareAllowed() || sess.hwFailed.Load() || usedHW {
		t.Fatalf("slow GPU burn-in did not become a session-local software plan")
	}
	if !strings.Contains(args, "-c:v libx264") || !strings.Contains(args, "-filter_complex_threads 2") {
		t.Fatalf("the replacement writer has the wrong encoder or thread budget: %s", args)
	}
	if switches := sess.EncoderSwitches(); len(switches) != 1 || switches[0] != 1 {
		t.Fatalf("missing encoder discontinuity: %v", switches)
	}
	other := m.newTestSession(t, "other-bitmap", time.Now())
	other.burnSubtitle = sess.burnSubtitle
	plan := planVideoEncode(c, "fast", 180, 1000, other.hardwareAllowed(), hdrInfo{}, other.burnSubtitle, "")
	if !plan.hardware || !c.Probe[HWNVENC].OK || sess.presetStep.Load() != 0 {
		t.Fatal("the throughput fallback disabled another session's GPU or changed the software preset")
	}
}

// Shutdown closes the process-wide render gate, so tests that shut a manager down reopen it for the ones that follow
func keepRenderGateOpen(t *testing.T) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if !renderGate.CloseAndWait(ctx) {
			t.Fatal("render gate still has running work")
		}
		renderGate = &workgroup.Gate{}
	})
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m := &Manager{
		cfg:      ManagerConfig{SessionIdleTimeout: time.Minute, CacheDir: t.TempDir()},
		sessions: map[string]*Session{},
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	t.Cleanup(m.cancel)
	return m
}

func (m *Manager) newTestSession(t *testing.T, id string, lastAccess time.Time) *Session {
	t.Helper()
	dir := filepath.Join(m.cfg.CacheDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sess := &Session{ID: id, Dir: dir, manager: m, inflight: map[string]*produceState{}, lastAccess: lastAccess}
	sess.ctx, sess.cancel = context.WithCancel(m.ctx)
	m.mu.Lock()
	m.sessions[id] = sess
	m.mu.Unlock()
	return sess
}

func TestShutdownClosesEverySession(t *testing.T) {
	keepRenderGateOpen(t)
	m := newTestManager(t)
	a := m.newTestSession(t, "a", time.Now())
	b := m.newTestSession(t, "b", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m.Shutdown(ctx)

	for _, sess := range []*Session{a, b} {
		if !sess.IsClosed() {
			t.Errorf("session %s survived shutdown", sess.ID)
		}
		if _, err := os.Stat(sess.Dir); !os.IsNotExist(err) {
			t.Errorf("session %s kept its cache dir: %v", sess.ID, err)
		}
	}
	if m.ctx.Err() == nil {
		t.Error("the manager context is still live after shutdown")
	}
}

// Sessions registered while shutdown snapshots would never be closed, and their ffmpeg would outlive the process
func TestRegisterAfterShutdownIsRefused(t *testing.T) {
	keepRenderGateOpen(t)
	m := newTestManager(t)
	m.Shutdown(context.Background())

	sess := &Session{ID: "late", Dir: filepath.Join(m.cfg.CacheDir, "late"), manager: m, inflight: map[string]*produceState{}}
	sess.ctx, sess.cancel = context.WithCancel(context.Background())
	if err := m.register(sess); err != ErrManagerClosed {
		t.Fatalf("register after shutdown returned %v, want ErrManagerClosed", err)
	}
	if !sess.IsClosed() {
		t.Error("the refused session was left open")
	}
	m.mu.Lock()
	count := len(m.sessions)
	m.mu.Unlock()
	if count != 0 {
		t.Errorf("the manager holds %d sessions after shutdown", count)
	}
}

// Closed sessions must produce nothing, because their directory is about to be removed
func TestClosedSessionRefusesToProduce(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "gone", time.Now())
	m.Remove("gone")

	ran := false
	err := sess.produce(context.Background(), "any", func(context.Context) error {
		ran = true
		return nil
	})
	if err != ErrSessionClosed {
		t.Fatalf("produce on a closed session returned %v, want ErrSessionClosed", err)
	}
	if ran {
		t.Error("a closed session still ran its producer")
	}
}

// One viewer seeking away cancels only that request, so the production cannot run under the leading caller's context
func TestProduceOutlivesTheLeadersCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager(t)
		sess := m.newTestSession(t, "shared", time.Now())

		release := make(chan struct{})
		var productions atomic.Int32
		work := func(ctx context.Context) error {
			productions.Add(1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		}

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leader := make(chan error, 1)
		go func() { leader <- sess.produce(leaderCtx, "artifact", work) }()
		// The first caller has to own the production before the second one joins it
		synctest.Wait()
		joiner := make(chan error, 1)
		go func() { joiner <- sess.produce(context.Background(), "artifact", work) }()
		synctest.Wait()

		cancelLeader()
		if err := <-leader; !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that gave up returned %v, want its own cancellation", err)
		}
		synctest.Wait()

		close(release)
		if err := <-joiner; err != nil {
			t.Fatalf("a waiter with a live context was failed by the leader's cancellation: %v", err)
		}
		if got := productions.Load(); got != 1 {
			t.Errorf("the key ran %d productions, want the one every waiter shares", got)
		}
	})
}

// Removing the directory under a live writer only recreates it as a stray
func TestCloseSessionKeepsDirWhenWorkIsStillRunning(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "busy", time.Now())
	if !sess.gate.Enter() {
		t.Fatal("could not register work on a fresh session")
	}
	defer sess.gate.Leave()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	m.closeSession(ctx, sess)

	if _, err := os.Stat(sess.Dir); err != nil {
		t.Fatalf("the cache dir was removed while a writer still held it: %v", err)
	}
}

func TestReapExpiredSessionsRemovesOnlyIdleOnes(t *testing.T) {
	m := newTestManager(t)
	now := time.Now()
	m.newTestSession(t, "fresh", now)
	m.newTestSession(t, "stale", now.Add(-2*time.Minute))

	reaped := m.reapExpiredSessions(now)
	if len(reaped) != 1 || reaped[0] != "stale" {
		t.Fatalf("reaped = %v, want [stale]", reaped)
	}
	if _, ok := m.Get("fresh"); !ok {
		t.Error("a session inside the idle timeout was reaped")
	}
}

func TestSweepReclaimsTheLastWriterAfterAbandonment(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "writers", time.Now())
	sess.Variants = []Variant{{Name: "v0"}, {Name: "v1"}}

	abandoned := sess.videoWriter(0)
	abandoned.running = true
	abandoned.lastUse = time.Now().Add(-10 * time.Minute)

	current := sess.videoWriter(1)
	current.running = true
	current.lastUse = time.Now().Add(-5 * time.Minute)

	m.sweepIdleWriters()

	if current.running {
		t.Error("the last writer retained capacity after abandonment")
	}
	if abandoned.running {
		t.Error("a writer nothing has pulled from in ten minutes kept its slot")
	}
}

// Clients may stay silent as long as the throttle lets the writer run ahead, so nothing below the abandon threshold stops
func TestSweepLeavesRecentlyUsedWritersAlone(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "quiet", time.Now())
	sess.Variants = []Variant{{Name: "v0"}, {Name: "v1"}}

	for i := range 2 {
		w := sess.videoWriter(i)
		w.running = true
		// Longer than the request-time idle timeout, well inside the abandon threshold
		w.lastUse = time.Now().Add(-45 * time.Second)
	}
	m.sweepIdleWriters()

	for i := range 2 {
		if !sess.videoWriter(i).running {
			t.Errorf("writer v%d was stopped after only 45 seconds of quiet", i)
		}
	}
}

// Running landing one-shots mean a request waits on that writer, whatever its own last-use says
func TestSweepRespectsLandings(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "landing", time.Now())
	sess.Variants = []Variant{{Name: "v0"}, {Name: "v1"}, {Name: "v2"}}

	current := sess.videoWriter(0)
	current.running = true
	current.lastUse = time.Now()

	landing := sess.videoWriter(1)
	landing.running = true
	landing.lastUse = time.Now().Add(-10 * time.Minute)
	landing.landingInFlight[7] = true

	stale := sess.videoWriter(2)
	stale.running = true
	stale.lastUse = time.Now().Add(-10 * time.Minute)

	m.sweepIdleWriters()

	if !landing.running {
		t.Error("a writer with a landing in flight was stopped underneath the waiting request")
	}
	if stale.running {
		t.Error("an abandoned writer kept its slot")
	}
}

// Audio and video are fetched on independent schedules, so a request of one kind must not cost the other its process
func TestRequestReaperDoesNotCrossKinds(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "kinds", time.Now())
	sess.Variants = []Variant{{Name: "v0"}}
	sess.Audios = []AudioRendition{{Name: "a0"}}

	video := sess.videoWriter(0)
	video.running = true
	video.lastUse = time.Now().Add(-time.Minute)

	audio := sess.audioWriter(0)
	audio.running = true
	audio.lastUse = time.Now().Add(-time.Minute)

	// What EnsureAudioSegment does
	sess.reapIdleWriters(-1, 0)

	if !video.running {
		t.Error("an audio request stopped the video writer")
	}
	if !audio.running {
		t.Error("the audio writer being served was stopped")
	}
}

func TestConcurrentWriterLaunchesRespectProcessLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	m := newTestManager(t)
	m.cfg.MaxLiveWriters = 2
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "writer")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\nread task_signal\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sess := m.newTestSession(t, "limited", time.Now())
	sess.Remux = true
	sess.SegmentCount = 10
	sess.SegmentDuration = 4
	writers := make([]*variantWriter, 32)
	sess.Variants = make([]Variant, len(writers))
	for i := range sess.Variants {
		sess.Variants[i].Name = fmt.Sprint("v", i)
	}
	for i := range writers {
		writers[i] = sess.videoWriter(i)
	}
	results := make(chan error, len(writers))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, w := range writers {
		wg.Go(func() {
			<-start
			w.mu.Lock()
			err := w.launchLocked(0)
			w.mu.Unlock()
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	launched := 0
	for err := range results {
		if err == nil {
			launched++
		} else if !errors.Is(err, ffmpegrun.ErrBusy) {
			t.Errorf("unexpected launch error: %v", err)
		}
	}
	if launched != m.cfg.MaxLiveWriters {
		t.Errorf("launched %d writers with limit %d", launched, m.cfg.MaxLiveWriters)
	}
	for _, w := range writers {
		w.stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !sess.gate.Wait(ctx) {
		t.Fatal("writers did not exit")
	}
	if got := m.liveWriters.Load(); got != 0 {
		t.Errorf("leaked %d writer reservations", got)
	}
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
	writers[0].mu.Lock()
	err := writers[0].launchLocked(0)
	writers[0].mu.Unlock()
	if err == nil || m.liveWriters.Load() != 0 {
		t.Errorf("failed start leaked a reservation: %v", err)
	}
}

func TestAudioAndVideoShareReservedCapacity(t *testing.T) {
	for _, audioFirst := range []bool{false, true} {
		m := newTestManager(t)
		m.cfg.MaxLiveWriters = 2
		a := m.newTestSession(t, "a", time.Now())
		b := m.newTestSession(t, "b", time.Now())
		c := m.newTestSession(t, "c", time.Now())
		for _, s := range []*Session{a, b} {
			if !s.acquireWriterSlot(audioFirst) {
				t.Fatal("first rendition was refused")
			}
		}
		for _, s := range []*Session{a, b} {
			if !s.acquireWriterSlot(!audioFirst) {
				t.Fatal("the paired rendition was starved at capacity")
			}
			if s.acquireWriterSlot(audioFirst) || c.acquireWriterSlot(audioFirst) {
				t.Fatal("extra rendition bypassed the limit")
			}
		}
		a.releaseWriterSlot(audioFirst)
		if c.acquireWriterSlot(audioFirst) {
			t.Fatal("one half of a playing pair released the other half's reservation")
		}
		a.releaseWriterSlot(!audioFirst)
		if !c.acquireWriterSlot(audioFirst) {
			t.Fatal("a finished pair did not release its reservation")
		}
		c.releaseWriterSlot(audioFirst)
		b.releaseWriterSlot(audioFirst)
		b.releaseWriterSlot(!audioFirst)
		if m.liveWriters.Load() != 0 {
			t.Fatal("pair reservations leaked")
		}
	}
}

func TestWriterRelaunchAndSwitchReuseCapacity(t *testing.T) {
	for _, tc := range []struct {
		audio bool
		limit int
	}{{false, 1}, {true, 1}, {false, 2}, {true, 2}} {
		t.Run(fmt.Sprintf("audio=%t/limit=%d", tc.audio, tc.limit), func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("shell fixture")
			}
			m := newTestManager(t)
			m.cfg.MaxLiveWriters = tc.limit
			m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "writer")
			if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\nread task_signal\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			sess := m.newTestSession(t, "relaunch", time.Now())
			sess.Remux = true
			sess.SegmentCount = 100
			sess.SegmentDuration = 4
			sess.Variants = []Variant{{Name: "v0"}, {Name: "v1"}}
			writer := sess.videoWriter(0)
			if tc.audio {
				sess.Audios = []AudioRendition{{}, {}}
				writer = sess.audioWriter(0)
			}
			for i := range 10 {
				writer.mu.Lock()
				err := writer.launchLocked(i)
				writer.mu.Unlock()
				if err != nil {
					t.Fatalf("relaunch %d at capacity: %v", i, err)
				}
				if active := m.liveWriters.Load(); active != 1 {
					t.Fatalf("reserved slots = %d", active)
				}
			}
			next := sess.videoWriter(1)
			if tc.audio {
				next = sess.audioWriter(1)
			}
			writer.mu.Lock()
			writer.waiters = 1
			writer.mu.Unlock()
			if err := next.releaseUnusedSibling(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !writer.isRunning() {
				t.Fatal("rendition switch stopped a writer serving another request")
			}
			writer.mu.Lock()
			writer.waiters = 0
			writer.mu.Unlock()
			if err := next.releaseUnusedSibling(context.Background()); err != nil {
				t.Fatal(err)
			}
			next.mu.Lock()
			err := next.launchLocked(10)
			next.mu.Unlock()
			if err != nil || writer.isRunning() || m.liveWriters.Load() != 1 {
				t.Fatalf("rendition switch did not reuse capacity with limit %d: %v", tc.limit, err)
			}
			next.stop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if !sess.gate.Wait(ctx) || m.liveWriters.Load() != 0 {
				t.Fatal("relaunch leaked a writer slot")
			}
		})
	}
}

func TestRenditionSwitchWaitsForStoppingSibling(t *testing.T) {
	for _, audio := range []bool{false, true} {
		t.Run(fmt.Sprint("audio=", audio), func(t *testing.T) {
			m := newTestManager(t)
			m.cfg.MaxLiveWriters = 1
			sess := m.newTestSession(t, "stopping", time.Now())
			sess.Variants = []Variant{{Name: "v0"}, {Name: "v1"}}
			sess.Audios = []AudioRendition{{}, {}}
			writer := sess.videoWriter
			if audio {
				writer = sess.audioWriter
			}
			old, next := writer(0), writer(1)
			old.done = make(chan struct{})
			if !sess.acquireWriterSlot(audio) {
				t.Fatal("could not reserve the stopping writer")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			err := next.releaseUnusedSibling(ctx)
			cancel()
			sess.releaseWriterSlot(audio)
			close(old.done)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the replacement did not wait for process exit: %v", err)
			}
			if err := next.releaseUnusedSibling(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAdmissionWaitsForReclaimedWriterCapacity(t *testing.T) {
	m := newTestManager(t)
	m.cfg.MaxLiveWriters = 1
	m.liveWriters.Store(1)
	sess := m.newTestSession(t, "abandoned", time.Now())
	sess.Variants = []Variant{{Name: "v0"}}
	writer := sess.videoWriter(0)
	writer.running = true
	writer.lastUse = time.Now().Add(-10 * time.Minute)
	writer.done = make(chan struct{})
	stopped := make(chan struct{})
	writer.cancel = func() { close(stopped) }
	finished := make(chan error, 1)
	go func() { finished <- m.waitForWriterCapacity(context.Background()) }()
	<-stopped
	select {
	case err := <-finished:
		t.Fatalf("admission returned before process exit: %v", err)
	default:
	}
	m.liveWriters.Store(0)
	close(writer.done)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("released writer capacity was not visible")
	}
}

// Restoration rebuilds the session from the token's claims, and the burn selection must survive it
func TestResurrectKeepsTheBurnSelection(t *testing.T) {
	info := &MediaInfo{Duration: 30, Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264", Width: 1280, Height: 720, FrameRate: 25},
		{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
		{Index: 2, CodecType: "subtitle", CodecName: "hdmv_pgs_subtitle", Language: "eng"},
	}}
	keepRenderGateOpen(t)
	m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: "/missing-ffmpeg", FFprobePath: "/missing-ffprobe"})
	t.Cleanup(func() { m.Shutdown(context.Background()) })

	index := 2
	opts := SessionOptions{FileID: "fixture", UserID: "u", InputPath: "/media/fixture.mkv", Info: info, BurnSubtitleIndex: &index}
	sess, err := m.ResurrectSession(context.Background(), "restored-session", opts)
	if err != nil {
		t.Fatalf("resurrect failed: %v", err)
	}
	if sess.burnSubtitle == nil || sess.burnSubtitle.StreamIndex != index {
		t.Fatalf("restored session lost the burn selection: %+v", sess.burnSubtitle)
	}
	if sess.Remux {
		t.Error("a burn-in session must not remux, since every frame is rewritten")
	}

	// Selections the source cannot satisfy must fail loudly rather than drop the subtitle
	missing := 9
	opts.BurnSubtitleIndex = &missing
	if _, err := m.ResurrectSession(context.Background(), "restored-missing", opts); err == nil {
		t.Error("an unavailable bitmap selection was restored as ordinary playback")
	}
}
