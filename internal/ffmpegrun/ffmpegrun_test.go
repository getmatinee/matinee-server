// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Guards how a stopped process is reported, since the transcoder judges hardware encoding broken from this error

package ffmpegrun

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestBackgroundSaturationLeavesPlaybackCapacityAndCancellationReleasesQueue(t *testing.T) {
	ConfigureLimits(1)
	defer ConfigureLimits(3)
	if err := background.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer background.Release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan error, maxPendingHelpers)
	for range maxPendingHelpers {
		go func() { results <- Run(ctx, "/bin/true", nil, Analysis) }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(backgroundQueue) != maxPendingHelpers && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(backgroundQueue) != maxPendingHelpers {
		t.Fatal("background work did not reach the admission queue")
	}
	if err := Run(ctx, "/bin/true", nil, Analysis); !errors.Is(err, ErrBusy) {
		t.Fatalf("overflow error = %v", err)
	}
	playbackCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := Run(playbackCtx, "/bin/true", nil, Playback); err != nil {
		t.Fatal("background helpers blocked playback", err)
	}
	cancel()
	for range maxPendingHelpers {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled helper error = %v", err)
		}
	}
	if len(backgroundQueue) != 0 {
		t.Fatal("cancelled helpers retained queue entries")
	}
}

func TestDownloadEncodingCannotOccupyAnalysisOrPlaybackCapacity(t *testing.T) {
	ConfigureLimits(1)
	defer ConfigureLimits(3)
	if err := downloads.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer downloads.Release()
	for _, class := range []WorkClass{Analysis, Playback} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := Run(ctx, "/bin/true", nil, class)
		cancel()
		if err != nil {
			t.Fatalf("download encoding blocked class %d: %v", class, err)
		}
	}
}

func TestStructuredStderrUsesTheSharedRunner(t *testing.T) {
	output, err := StderrOutput(context.Background(), "/bin/sh", []string{"-c", "echo silence_start: 42 >&2"}, Analysis)
	if err != nil || string(output) != "silence_start: 42\n" {
		t.Fatalf("structured stderr = %q, error = %v", output, err)
	}
}

// Seek cancels the one-shot it waited on, and reading that kill as a failure drops the session to software for the whole film
func TestACancelledRunReportsTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := Run(ctx, "/bin/sleep", []string{"30"}, Playback)
	if err == nil {
		t.Fatal("expected an error from a cancelled run")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
	if strings.Contains(err.Error(), "failed") {
		t.Errorf("a cancelled run must not read as a failure: %v", err)
	}
}

func TestAnExpiredDeadlineReportsTheContextError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := Run(ctx, "/bin/sleep", []string{"30"}, Playback)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to wrap context.DeadlineExceeded", err)
	}
}

func TestARealFailureStillReportsAsOne(t *testing.T) {
	err := Run(context.Background(), "/bin/sh", []string{"-c", "echo boom >&2; exit 1"}, Playback)
	if err == nil {
		t.Fatal("expected an error from a non-zero exit")
	}
	if !strings.Contains(err.Error(), "failed") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want a failure carrying the stderr tail", err)
	}
}

func TestWaitErrorNamesTheOOMKillerRatherThanTheEncoder(t *testing.T) {
	killed := errors.New("signal: killed")
	err := WaitError("ffmpeg writer", killed, "")
	if !strings.Contains(err.Error(), "out-of-memory") {
		t.Errorf("err = %v, want a kill with no output to name the OOM killer", err)
	}
	if strings.Contains(err.Error(), "()") {
		t.Errorf("err = %v, want no empty parentheses", err)
	}

	withOutput := WaitError("ffmpeg writer", killed, "Invalid data found when processing input")
	if !strings.Contains(withOutput.Error(), "Invalid data") {
		t.Errorf("err = %v, want the stderr tail kept when there is one", withOutput)
	}
	if strings.Contains(withOutput.Error(), "out-of-memory") {
		t.Errorf("err = %v, a process that logged a reason was not OOM-killed", withOutput)
	}
}

func TestLimitedBufferRejectsOverflowAndCancelsProducer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	buffer := LimitedBuffer{Limit: 8, Cancel: cancel}
	if n, err := buffer.Write([]byte("12345678")); err != nil || n != 8 {
		t.Fatalf("exact limit: %d, %v", n, err)
	}
	if n, err := buffer.Write([]byte("9")); !errors.Is(err, ErrOutputLimit) || n != 0 {
		t.Fatalf("overflow: %d, %v", n, err)
	}
	if ctx.Err() == nil || !errors.Is(buffer.Err(), ErrOutputLimit) || buffer.String() != "12345678" {
		t.Fatalf("overflow state: %v, %v, %q", ctx.Err(), buffer.Err(), buffer.String())
	}
	if _, err := buffer.Write(nil); !errors.Is(err, ErrOutputLimit) {
		t.Fatal("overflow was not retained")
	}
}

func TestOutputLimitStopsAStillRunningProducer(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := Output(ctx, executable, []string{"-test.run=^TestOutputProducer$", "--", "overflow"}, Playback)
	if !errors.Is(err, ErrOutputLimit) || out != nil || ctx.Err() != nil {
		t.Fatalf("oversized output must stop before the deadline and return no partial data: len=%d, error=%v, context=%v", len(out), err, ctx.Err())
	}
}

func TestOutputProducer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "overflow" {
		return
	}
	chunk := make([]byte, 8192)
	for range 8192 {
		if _, err := os.Stdout.Write(chunk); err != nil {
			break
		}
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestOutputPreservesCompleteData(t *testing.T) {
	out, err := Output(context.Background(), "/bin/echo", []string{"complete"}, Playback)
	if err != nil || string(out) != "complete\n" {
		t.Fatalf("output = %q, %v", out, err)
	}
}

func TestScanOutputCancelsAProducerWhenTheConsumerRejectsInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rejected := errors.New("invalid output")
	start := time.Now()
	err := ScanOutput(ctx, "/bin/sleep", []string{"30"}, Playback, func(io.Reader) error { return rejected })
	if !errors.Is(err, rejected) || time.Since(start) >= time.Second {
		t.Fatalf("consumer rejection did not stop producer promptly: %v, %v", err, time.Since(start))
	}
}

func TestScanOutputDeliversCompleteOutputAndProcessErrors(t *testing.T) {
	for _, fail := range []bool{false, true} {
		script := "printf packets"
		if fail {
			script += "; exit 1"
		}
		var data []byte
		err := ScanOutput(context.Background(), "/bin/sh", []string{"-c", script}, Playback, func(reader io.Reader) error {
			var err error
			data, err = io.ReadAll(reader)
			return err
		})
		if string(data) != "packets" || (err != nil) != fail {
			t.Fatalf("output=%q err=%v want failure=%t", data, err, fail)
		}
	}
}

// Intro detection holds the analysis slot for minutes at a time, which must not stall a viewer's seek previews
func TestPreviewRunsDoNotQueueBehindAnalysis(t *testing.T) {
	if err := background.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer background.Release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, class := range []WorkClass{Preview, PreviewNormal} {
		if err := Run(ctx, "/bin/true", nil, class); err != nil {
			t.Fatalf("class %d waited behind analysis: %v", class, err)
		}
	}
}

func TestOnlyLoweredClassesRenice(t *testing.T) {
	previous := lowerPriority
	t.Cleanup(func() { lowerPriority = previous })
	cases := []struct {
		name  string
		class WorkClass
		want  bool
	}{
		{"playback keeps its priority", Playback, false},
		{"analysis runs low", Analysis, true},
		{"downloads run low", Download, true},
		{"probes of a scan run low", Scan, true},
		{"previews run low by default", Preview, true},
		{"previews an admin set to normal keep their priority", PreviewNormal, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lowered := false
			lowerPriority = func(int, int) { lowered = true }
			if err := Run(context.Background(), "/bin/true", nil, tc.class); err != nil {
				t.Fatal(err)
			}
			if lowered != tc.want {
				t.Errorf("reniced = %t, want %t", lowered, tc.want)
			}
		})
	}
}
