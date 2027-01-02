// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Continuous HLS writers, one long-running ffmpeg per rendition that seeks once

package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/procprio"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
)

// Handlers that add their own deadline keep it above this, so a failure surfaces the encoder's error
const SegmentWaitTimeout = 40 * time.Second

const (
	writerPollInterval = 100 * time.Millisecond
	writerIdleTimeout  = 20 * time.Second
	// Keeps a segment that keeps failing from spawning ffmpeg on every poll
	relaunchBackoff = 2 * time.Second
	// Shields a fresh encoder from the second request a seek leaves on the writer, which would relaunch over it every poll
	launchGrace  = 3 * time.Second
	throttleTick = time.Second
	// Shorter windows let one slow segment read as a slow host
	paceWindow = 30 * time.Second
	// One slow stretch must not walk the preset down several rungs at once
	paceCooldown = 30 * time.Second
	// Processes stuck in a dead network share ignore the kill, and the writer lock must not wait for them
	exitGrace = 3 * time.Second
	// Attempts at one position before the source counts as broken
	maxLaunchFailures = 3
	// The prune may have made room by then
	storageFullRetry = 10 * time.Second
)

// Shorter than the 90 seconds after which the players give up, and longer than any source a viewer could follow needs for one segment
var stuckAfter = 75 * time.Second

// Long enough for a sleeping disk, and short enough to leave the software encoder time within one segment wait
var hwFirstOutput = 15 * time.Second

// Every encoder failed at the position a client asks for
var ErrTranscodeFailed = errors.New("the source could not be encoded")

// The encoder still runs but has not reached the segment
var ErrSegmentTimeout = errors.New("the segment was not produced in time")

var errHWSilent = errors.New("the hardware encoder produced nothing in time")

var errStuck = errors.New("no encoder produced the segment in time")

// The cache volume has no room left for the segment
var ErrStorageFull = errors.New("no space left for the conversion")

// Encoders hand over the reason as text, in the words of the system they run on
func storageFull(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return slices.ContainsFunc([]string{"no space left on device", "disk quota exceeded", "not enough space on the disk"}, func(reason string) bool {
		return strings.Contains(text, reason)
	})
}

// Software encoders exit on their own errors, so only a GPU plan is watched
func (p videoEncodePlan) guard() ffmpegrun.Guard {
	if !p.hardware {
		return ffmpegrun.Guard{}
	}
	return ffmpegrun.Guard{StopOn: noHWDecoderLine, MaxRun: hwFirstOutput}
}

// Players ask again after every timeout, so one wait spans their requests and ends when they stay away
type segmentWait struct {
	since time.Time
	asked time.Time
}

type variantWriter struct {
	sess            *Session
	variantIdx      int
	audio           *AudioRendition
	dir             string
	mu              sync.Mutex
	cmd             *exec.Cmd
	done            chan struct{}
	slot            *atomic.Bool
	cancel          context.CancelFunc
	stdin           io.WriteCloser
	startSeg        int
	served          int
	produced        int
	running         bool
	reachedEnd      bool
	paused          bool
	usedHW          bool
	upload          string
	silent          bool
	failures        int
	lastErr         error
	lastArgs        []string
	lastUse         time.Time
	waiters         int
	waits           map[int]segmentWait
	lastLaunch      time.Time
	paceAt          time.Time
	paceProduced    int
	lastDowngrade   time.Time
	lastResume      time.Time
	landingInFlight map[int]bool
}

func (w *variantWriter) segmentPath(seg int) string {
	return filepath.Join(w.dir, fmt.Sprintf("seg-%d.ts", seg))
}

func (w *variantWriter) label() string {
	if w.audio != nil {
		return fmt.Sprintf("a%d", w.variantIdx)
	}
	return fmt.Sprintf("v%d", w.variantIdx)
}

// Holds the lock readers take, and returns the process completion to wait on
func (w *variantWriter) stopIfIdle(timeout time.Duration) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waiters > 0 || len(w.landingInFlight) > 0 || time.Since(w.lastUse) <= timeout {
		return nil
	}
	w.stopLocked()
	return w.done
}

func (w *variantWriter) isRunning() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

func (w *variantWriter) lastUsedAt() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastUse
}

func (w *variantWriter) debugThrottle(action, format string, args ...any) {
	if !w.sess.manager.debugEnabled() {
		return
	}
	logbuffer.Logf("debug", "transcode", "Throttle %s for session %s %s (%s)", action, w.sess.ID, w.label(), fmt.Sprintf(format, args...))
}

func (w *variantWriter) ensureSegment(ctx context.Context, segIdx int) (string, error) {
	w.mu.Lock()
	w.waiters++
	w.lastUse = time.Now()
	if segIdx > w.served {
		w.served = segIdx
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.waiters--
		w.mu.Unlock()
	}()
	path := w.segmentPath(segIdx)
	if fileNonEmpty(path) {
		return path, nil
	}
	if err := w.releaseUnusedSibling(ctx); err != nil {
		return "", err
	}
	deadline := time.Now().Add(SegmentWaitTimeout)
	for {
		if fileNonEmpty(path) {
			return path, nil
		}
		if w.sess.closed.Load() {
			return "", ErrSessionClosed
		}
		// Waiting requests keep their writer in use, or the idle reaper stops the writer they wait for
		w.mu.Lock()
		w.lastUse = time.Now()
		stuck := w.waitedLocked(segIdx) > stuckAfter
		if stuck {
			w.stopLocked()
			delete(w.waits, segIdx)
		}
		w.mu.Unlock()
		if stuck {
			return "", fmt.Errorf("%s segment %d: %w: %w", w.label(), segIdx, ErrTranscodeFailed, errStuck)
		}
		if err := w.ensureRunningFor(segIdx); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(writerPollInterval):
		}
		if time.Now().After(deadline) {
			w.mu.Lock()
			lastErr := w.lastErr
			w.mu.Unlock()
			if lastErr != nil {
				return "", fmt.Errorf("%s segment %d not produced: %w", w.label(), segIdx, lastErr)
			}
			return "", fmt.Errorf("%s segment %d: %w", w.label(), segIdx, ErrSegmentTimeout)
		}
	}
}

// How long players have been asking for a segment that no encoder produced
func (w *variantWriter) waitedLocked(segIdx int) time.Duration {
	now := time.Now()
	maps.DeleteFunc(w.waits, func(_ int, wait segmentWait) bool { return now.Sub(wait.asked) > SegmentWaitTimeout/2 })
	wait, ok := w.waits[segIdx]
	if !ok {
		wait.since = now
		if w.waits == nil {
			w.waits = map[int]segmentWait{}
		}
	}
	wait.asked = now
	w.waits[segIdx] = wait
	return now.Sub(wait.since)
}

// Retiring the unread rendition before launching its replacement leaves spare capacity for other sessions
func (w *variantWriter) releaseUnusedSibling(ctx context.Context) error {
	w.mu.Lock()
	reserved := w.slot != nil && w.slot.Load()
	w.mu.Unlock()
	if reserved {
		return nil
	}
	w.sess.writersMu.Lock()
	list := w.sess.writers
	if w.audio != nil {
		list = w.sess.audioWriters
	}
	siblings := append([]*variantWriter(nil), list...)
	w.sess.writersMu.Unlock()
	for _, other := range siblings {
		if other == nil || other == w {
			continue
		}
		other.mu.Lock()
		if other.done == nil || other.waiters > 0 || len(other.landingInFlight) > 0 {
			other.mu.Unlock()
			continue
		}
		done := other.done
		select {
		case <-done:
			other.mu.Unlock()
			continue
		default:
		}
		other.stopLocked()
		other.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	return nil
}

func (w *variantWriter) pastEndError() error {
	if w.audio != nil {
		return ErrSegmentPastEnd
	}
	return w.sess.pastEndError()
}

func (w *variantWriter) ensureRunningFor(segIdx int) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.willReachSoonLocked(segIdx) {
		w.resumeIfOutrunLocked(segIdx)
		return nil
	}

	// Young encoders are left alone until their first segment, which releases their own request
	if w.running && time.Since(w.lastLaunch) < launchGrace {
		w.resumeIfOutrunLocked(segIdx)
		return nil
	}

	// An encoder that read its input to the end without writing this segment proves the track ends before it
	if !w.running && w.reachedEnd && segIdx >= w.startSeg && segIdx > w.highestProducedLocked() {
		if w.audio == nil && !w.sess.Remux {
			w.sess.capVideoSegments(w.produced + 1)
		}
		return fmt.Errorf("%s segment %d: %w", w.label(), segIdx, w.pastEndError())
	}

	// Failed launches fall back to software and back off, with no landing so a broken file is not amplified
	if !w.running && w.lastErr != nil {
		// No frame at the launch position means the track ended there, which no relaunch or encoder can change
		if inputExhausted(w.lastErr) {
			if w.audio == nil && !w.sess.Remux {
				w.sess.capVideoSegments(w.startSeg)
			}
			return fmt.Errorf("%s segment %d: %w: %w", w.label(), segIdx, w.pastEndError(), w.lastErr)
		}
		// Neither another encoder nor another attempt finds room, while a later request may
		if storageFull(w.lastErr) && time.Since(w.lastLaunch) < storageFullRetry {
			return fmt.Errorf("%s segment %d: %w: %w", w.label(), segIdx, ErrStorageFull, w.lastErr)
		}
		if w.usedHW && !storageFull(w.lastErr) {
			w.sess.noteHWFailure(segIdx, w.lastErr, w.lastArgs, w.upload)
			return w.launchLocked(segIdx)
		}
		if w.failures >= maxLaunchFailures {
			return fmt.Errorf("%s segment %d: %w: %w", w.label(), segIdx, ErrTranscodeFailed, w.lastErr)
		}
		if time.Since(w.lastLaunch) < relaunchBackoff {
			return nil
		}
		return w.launchLocked(segIdx)
	}

	// Copy and audio encodes are near-instant, so those writers skip the landing, and the last segment has no slot after it
	if w.audio == nil && !w.sess.Remux && segIdx+1 < w.sess.videoSegmentCount() {
		w.landingInFlight[segIdx] = true
		go w.runLanding(segIdx)
		return w.launchLocked(segIdx + 1)
	}
	return w.launchLocked(segIdx)
}

// Bounded so the seek cannot freeze for the whole segment timeout, and a failure relaunches the writer there
func (w *variantWriter) runLanding(segIdx int) {
	ctx, cancel := context.WithTimeout(w.sess.ctx, 30*time.Second)
	err := w.sess.oneShotVideoSegment(ctx, w.variantIdx, segIdx)
	cancel()
	w.mu.Lock()
	delete(w.landingInFlight, segIdx)
	if err != nil && !storageFull(err) && !fileNonEmpty(w.segmentPath(segIdx)) && segIdx < w.sess.videoSegmentCount() && (!w.running || w.startSeg > segIdx) {
		_ = w.launchLocked(segIdx)
	}
	w.mu.Unlock()
}

// Caches a high-water mark so each call only stats the newly written segments
func (w *variantWriter) highestProducedLocked() int {
	if w.produced < w.startSeg-1 {
		w.produced = w.startSeg - 1
	}
	for fileNonEmpty(w.segmentPath(w.produced + 1)) {
		w.produced++
	}
	return w.produced
}

// Within the seek threshold of what the writer already produced, so no relaunch is needed
func (w *variantWriter) willReachSoonLocked(segIdx int) bool {
	// Running landing one-shot for this segment means its file is what to wait for
	if w.landingInFlight[segIdx] {
		return true
	}
	if !w.running || segIdx < w.startSeg {
		return false
	}
	probe := segIdx - w.sess.manager.cfg.SeekThreshold
	if probe <= w.startSeg {
		return true
	}
	return fileNonEmpty(w.segmentPath(probe))
}

// Resumes as soon as a request asks past the producer, instead of losing up to a full throttle tick
func (w *variantWriter) resumeIfOutrunLocked(segIdx int) {
	if w.stdin == nil || segIdx <= w.produced {
		return
	}
	// Clearing the flag only proves the byte reached the pipe, so re-send while the request still outruns the producer
	if !w.paused && time.Since(w.lastResume) < throttleTick {
		return
	}
	if _, err := io.WriteString(w.stdin, "u"); err == nil {
		w.lastResume = time.Now()
		wasPaused := w.paused
		w.paused = false
		if wasPaused {
			w.resetPaceLocked()
			w.debugThrottle("resumed", "segment %d outran producer", segIdx)
		}
	}
}

func (w *variantWriter) launchLocked(segIdx int) error {
	retained := w.slot != nil && w.slot.Swap(false)
	done := w.done
	w.stopLocked()
	if done != nil {
		select {
		case <-done:
		case <-time.After(exitGrace):
			if retained {
				// Handed back before the exit is awaited, so whoever sees the flag last releases the slot once
				slot := w.slot
				slot.Store(true)
				go func() {
					<-done
					if slot.Swap(false) {
						w.sess.releaseWriterSlot(w.audio != nil)
					}
				}()
			}
			return fmt.Errorf("the previous encoder is still stopping: %w", ffmpegrun.ErrBusy)
		}
	}

	// The second path that can recreate a session directory, so it is gated exactly like produce
	if !w.sess.gate.Enter() {
		if retained {
			w.sess.releaseWriterSlot(w.audio != nil)
		}
		return ErrSessionClosed
	}
	if !retained && !w.sess.acquireWriterSlot(w.audio != nil) {
		w.sess.gate.Leave()
		return ffmpegrun.ErrBusy
	}
	launched := false
	defer func() {
		if !launched {
			w.sess.releaseWriterSlot(w.audio != nil)
			w.sess.gate.Leave()
		}
	}()
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return err
	}
	var args []string
	useHW, upload := false, ""
	if w.audio != nil {
		args = audioHLSWriterArgs(w.sess.InputPath, w.dir, *w.audio, w.sess.SegmentDuration, segIdx, w.sess.manager.ffmpegThreads)
	} else if w.sess.Remux {
		args = videoHLSRemuxArgs(w.sess.InputPath, w.dir, w.sess.videoSegStart(segIdx), segIdx)
	} else {
		caps := w.sess.manager.Capabilities()
		useHW = caps.Selected != HWNone && w.sess.hardwareAllowed()
		seg := w.sess.SegmentDuration
		fps := 0.0
		if v := w.sess.Info.PrimaryVideo(); v != nil {
			fps = v.FrameRate
		}
		if fps <= 0 {
			fps = 24
		}
		v := w.sess.Variants[w.variantIdx]
		plan := planVideoEncode(caps, w.sess.softwarePreset(), v.Height, v.BitrateKbps, useHW, w.sess.sourceHDR(), w.sess.burnSubtitle, w.sess.uploadFormat())
		useHW, upload = plan.hardware, plan.upload
		args = plan.hlsArgs(w.sess.InputPath, w.dir, seg, fps, segIdx, w.sess.manager.ffmpegThreads)
	}

	procCtx, cancel := context.WithCancel(w.sess.ctx)
	cmd := exec.CommandContext(procCtx, w.sess.manager.cfg.FFmpegPath, remotemedia.FFmpegArgs(args)...)
	stderr := ffmpegrun.TailBuffer{Stop: func() { _ = cmd.Process.Kill() }}
	if useHW {
		stderr.StopOn = noHWDecoderLine
	}
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	// The throttle pauses and resumes ffmpeg through stdin with 'p' and 'u'
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	// The landing one-shot the user waits on stays at normal priority, downloads run at +10
	procprio.Lower(cmd.Process.Pid, 5)
	w.cmd = cmd
	done = make(chan struct{})
	slot := &atomic.Bool{}
	slot.Store(true)
	w.done = done
	w.slot = slot
	w.cancel = cancel
	w.stdin = stdin
	if segIdx != w.startSeg {
		w.failures = 0
	}
	w.startSeg = segIdx
	w.served = segIdx
	w.produced = segIdx - 1
	w.running = true
	w.reachedEnd = false
	w.paused = false
	w.usedHW = useHW
	w.upload = upload
	w.silent = false
	w.lastErr = nil
	w.lastArgs = args
	w.lastLaunch = time.Now()
	// Fresh processes have a fresh speed, so nothing measured about the old one may carry over
	w.paceAt = time.Now()
	w.paceProduced = segIdx - 1

	launched = true
	go func() {
		defer w.sess.gate.Leave()
		err := cmd.Wait()
		if slot.Swap(false) {
			w.sess.releaseWriterSlot(w.audio != nil)
		}
		close(done)
		w.mu.Lock()
		if w.cmd == cmd {
			w.running = false
			w.paused = false
			w.cmd = nil
			w.cancel = nil
			w.stdin = nil
			// Clean EOF or our own cancellation is not a failure
			if err != nil && procCtx.Err() == nil {
				w.lastErr = ffmpegrun.WaitError("ffmpeg writer", err, stderr.String())
				if w.silent {
					w.lastErr = errHWSilent
				}
				if w.highestProducedLocked() >= w.startSeg {
					w.failures = 0
				} else if !useHW {
					w.failures++
				}
			}
			w.reachedEnd = err == nil && procCtx.Err() == nil
		}
		w.mu.Unlock()
		cancel()
	}()
	go w.throttle(procCtx, cmd)
	return nil
}

// Pauses ffmpeg once AheadHigh segments past the client and resumes within AheadLow
func (w *variantWriter) throttle(procCtx context.Context, cmd *exec.Cmd) {
	tick := time.NewTicker(throttleTick)
	defer tick.Stop()
	for {
		select {
		case <-procCtx.Done():
			return
		case <-tick.C:
		}
		w.mu.Lock()
		if w.cmd != cmd || !w.running || w.stdin == nil {
			w.mu.Unlock()
			return
		}
		ahead := w.highestProducedLocked() - w.served
		if !w.paused && ahead >= w.sess.manager.cfg.AheadHigh {
			if _, err := io.WriteString(w.stdin, "p"); err == nil {
				w.paused = true
				w.resetPaceLocked()
				w.debugThrottle("paused", "%d segments ahead", ahead)
			}
		} else if w.paused && ahead <= w.sess.manager.cfg.AheadLow {
			if _, err := io.WriteString(w.stdin, "u"); err == nil {
				w.paused = false
				w.resetPaceLocked()
				w.debugThrottle("resumed", "%d segments ahead", ahead)
			}
		}
		w.watchPaceLocked()
		if w.cmd == cmd && w.usedHW && !w.paused && w.produced < w.startSeg && time.Since(w.lastLaunch) > hwFirstOutput {
			w.silent = true
			_ = cmd.Process.Kill()
		}
		w.mu.Unlock()
	}
}

// Called on launch, pause and resume, so the measurement never spans time the process was not encoding
func (w *variantWriter) resetPaceLocked() {
	w.paceAt = time.Now()
	w.paceProduced = w.highestProducedLocked()
}

// Waiting viewers can trigger software burn-in or a faster software preset
func (w *variantWriter) watchPaceLocked() {
	// Hardware burn-in writers qualify, since they recover by dropping the composite
	burnOnHardware := w.usedHW && w.sess.burnSubtitle != nil && !w.sess.burnPaceFailed.Load()
	if w.audio != nil || w.sess.Remux || w.paused || (w.usedHW && !burnOnHardware) {
		return
	}
	produced := w.highestProducedLocked()
	// Only a request for something not yet produced proves the client is waiting rather than sitting on a full buffer
	if w.served <= produced {
		w.resetPaceLocked()
		return
	}
	if w.paceAt.IsZero() {
		w.resetPaceLocked()
		return
	}
	elapsed := time.Since(w.paceAt)
	if elapsed < paceWindow {
		return
	}
	// Measured over the window only, so the seek and filter-graph priming of the launch cannot drag it down forever
	rate := float64(produced-w.paceProduced) * w.sess.SegmentDuration / elapsed.Seconds()
	w.resetPaceLocked()
	if rate >= 1 {
		return
	}
	if !w.lastDowngrade.IsZero() && time.Since(w.lastDowngrade) < paceCooldown {
		return
	}
	w.lastDowngrade = time.Now()
	next := produced + 1
	if burnOnHardware {
		if !w.sess.noteBurnPaceFailure(next) {
			return
		}
	} else if !w.sess.degradePreset(next) {
		return
	}
	// Relaunch through the landing path, so the segment the viewer is blocked on is covered by a one-shot
	if next+1 < w.sess.videoSegmentCount() {
		w.landingInFlight[next] = true
		go w.runLanding(next)
		_ = w.launchLocked(next + 1)
		return
	}
	_ = w.launchLocked(next)
}

func (w *variantWriter) stopLocked() {
	if w.cancel != nil {
		w.cancel()
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	w.cmd = nil
	w.cancel = nil
	w.stdin = nil
	w.running = false
}

func (w *variantWriter) stop() {
	w.mu.Lock()
	w.stopLocked()
	w.mu.Unlock()
}
