// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package ffmpegrun runs ffmpeg-family commands under shared admission limits and wraps failures with the stderr tail
package ffmpegrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/procprio"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/workgroup"
)

var ErrBusy = errors.New("transcoder busy")

type WorkClass uint8

const (
	Playback WorkClass = iota
	Analysis
	Download
	// Seek previews at low CPU priority, on a limiter of their own so intro detection never holds them back
	Preview
	// Seek previews an admin lets compete with everything else for the CPU
	PreviewNormal
	// Probes of library scans, which come by the thousand and must never fill the slots a viewer waits for
	Scan
)

const maxPendingHelpers = 64

var foreground = workgroup.NewLimiter(max(1, min(3, runtime.NumCPU()/2)))
var background = workgroup.NewLimiter(1)
var downloads = workgroup.NewLimiter(max(1, min(3, runtime.NumCPU()/2)-1))
var previews = workgroup.NewLimiter(1)
var scans = workgroup.NewLimiter(max(1, min(4, runtime.NumCPU()/2)))
var foregroundQueue = make(chan struct{}, maxPendingHelpers)
var backgroundQueue = make(chan struct{}, maxPendingHelpers)
var downloadQueue = make(chan struct{}, maxPendingHelpers)
var previewQueue = make(chan struct{}, maxPendingHelpers)
var scanQueue = make(chan struct{}, maxPendingHelpers)

var lowerPriority = procprio.Lower

// Playback has reserved helper slots. Background work reserves one analysis slot alongside bounded download encodes
func ConfigureLimits(limit int) {
	foreground.SetLimit(max(1, limit))
	downloads.SetLimit(max(1, limit-1))
}

// Never shrink this under running work, or a viewer's batches queue behind background ones
func ConfigurePreviewLimit(limit int) {
	previews.SetLimit(max(1, limit))
}

func Run(ctx context.Context, bin string, args []string, class WorkClass) error {
	return run(ctx, bin, args, class, nil, nil, Guard{})
}

var ErrRunTooLong = errors.New("the command ran into its time limit")

// Ends a command that hangs on a GPU instead of exiting, on a line of its stderr or after MaxRun. Zero values switch either off
type Guard struct {
	StopOn string
	MaxRun time.Duration
}

// The time a command waits for a free slot does not count towards MaxRun
func RunGuarded(ctx context.Context, bin string, args []string, class WorkClass, guard Guard) error {
	return run(ctx, bin, args, class, nil, nil, guard)
}

// Captures at most 32 MiB of stdout. Exceeding the limit stops the command and returns no partial result
func Output(ctx context.Context, bin string, args []string, class WorkClass) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout := LimitedBuffer{Limit: 32 << 20, Cancel: cancel}
	err := run(ctx, bin, args, class, &stdout, nil, Guard{})
	if limitErr := stdout.Err(); limitErr != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(bin), limitErr)
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func StderrOutput(ctx context.Context, bin string, args []string, class WorkClass) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stderr := LimitedBuffer{Limit: 1 << 20, Cancel: cancel}
	err := run(ctx, bin, args, class, nil, &stderr, Guard{})
	if limitErr := stderr.Err(); limitErr != nil {
		return nil, limitErr
	}
	if err != nil {
		return nil, err
	}
	return stderr.Bytes(), nil
}

// The consumer bounds retained data and line sizes. Its failure cancels the producer
func ScanOutput(ctx context.Context, bin string, args []string, class WorkClass, consume func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	result := make(chan error, 1)
	go func() {
		err := consume(reader)
		if err != nil {
			cancel()
		}
		_ = reader.CloseWithError(err)
		result <- err
	}()
	runErr := run(ctx, bin, args, class, writer, nil, Guard{})
	_ = writer.Close()
	if err := <-result; err != nil {
		return fmt.Errorf("%s output: %w", filepath.Base(bin), err)
	}
	return runErr
}

// Banner off and errors only, so the stderr tail a failure carries names its cause. Works for ffprobe as well
func QuietArgs(extra ...string) []string {
	return append([]string{"-hide_banner", "-loglevel", "error"}, extra...)
}

// Closes stdin as well, which only the live HLS writers keep open since the throttle writes its pause commands there
func BatchArgs(extra ...string) []string {
	return QuietArgs(append([]string{"-nostdin"}, extra...)...)
}

// Signal with nothing on stderr means a kill from outside, most often the OOM killer, not the encoder rejecting the work
func WaitError(what string, err error, stderr string) error {
	tail := stderrTail(stderr)
	if tail == "" && strings.Contains(err.Error(), "signal:") {
		return fmt.Errorf("%s was killed (%v), which is usually the out-of-memory killer rather than a fault in the encode", what, err)
	}
	if tail == "" {
		return fmt.Errorf("%s failed: %w", what, err)
	}
	return fmt.Errorf("%s failed: %w (%s)", what, err, tail)
}

// The first line of a failure names its cause, so a cut tighter than the diagnostic buffer loses the one line worth reading
func stderrTail(s string) string {
	msg := remotemedia.Redact(strings.TrimSpace(s))
	if len(msg) > diagnosticBytes {
		return msg[len(msg)-diagnosticBytes:]
	}
	return msg
}

func run(ctx context.Context, bin string, args []string, class WorkClass, stdout, stderrOutput io.Writer, guard Guard) error {
	limiter, queue := foreground, foregroundQueue
	switch class {
	case Playback:
	case Analysis:
		limiter, queue = background, backgroundQueue
	case Download:
		limiter, queue = downloads, downloadQueue
	case Preview, PreviewNormal:
		limiter, queue = previews, previewQueue
	case Scan:
		limiter, queue = scans, scanQueue
	default:
		return fmt.Errorf("unknown process work class %d", class)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	default:
		return ErrBusy
	}
	if err := limiter.Acquire(ctx); err != nil {
		return err
	}
	defer limiter.Release()
	cmd := exec.CommandContext(ctx, bin, remotemedia.FFmpegArgs(args)...)
	if stdout != nil {
		cmd.Stdout = stdout
	}
	stderr := TailBuffer{StopOn: guard.StopOn, Stop: func() { _ = cmd.Process.Kill() }}
	cmd.Stderr = &stderr
	if stderrOutput != nil {
		cmd.Stderr = io.MultiWriter(&stderr, stderrOutput)
	}
	// killed ffmpeg can leave a child holding the stderr pipe, and without a wait delay Wait would block on it forever
	cmd.WaitDelay = 5 * time.Second
	tool := filepath.Base(bin)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s failed to start: %w", tool, err)
	}
	if class != Playback && class != PreviewNormal {
		lowerPriority(cmd.Process.Pid, 10)
	}
	var tooLong atomic.Bool
	if guard.MaxRun > 0 {
		limit := time.AfterFunc(guard.MaxRun, func() {
			tooLong.Store(true)
			_ = cmd.Process.Kill()
		})
		defer limit.Stop()
	}
	if err := cmd.Wait(); err != nil {
		// cancelled context arrives as "signal: killed" with an empty stderr, which must not read as an encoder failure
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%s stopped: %w", tool, ctxErr)
		}
		if tooLong.Load() {
			return fmt.Errorf("%s: %w after %s (%s)", tool, ErrRunTooLong, guard.MaxRun, stderrTail(stderr.String()))
		}
		return WaitError(tool, err, stderr.String())
	}
	return nil
}
