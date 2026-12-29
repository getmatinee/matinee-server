// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Real FFmpeg playback must make progress while downloads and analysis occupy their reservations

package transcode

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

func TestFFmpegPlaybackUnderBackgroundLoad(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("MATINEE_TEST_FFMPEG"), os.Getenv("MATINEE_TEST_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("set MATINEE_TEST_FFMPEG and MATINEE_TEST_FFPROBE to run real playback")
	}
	t.Cleanup(func() {
		for _, name := range []string{"memory.peak", "memory.events", "cpu.stat"} {
			if data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", name)); err == nil {
				t.Logf("cgroup %s: %s", name, strings.TrimSpace(string(data)))
			}
		}
	})
	keepRenderGateOpen(t)
	t.Cleanup(func() { ffmpegrun.ConfigureLimits(max(1, min(3, runtime.NumCPU()/2))) })
	viewers := 2
	if value := os.Getenv("MATINEE_TEST_VIEWERS"); value != "" {
		var err error
		viewers, err = strconv.Atoi(value)
		if err != nil || viewers < 1 || viewers > 8 {
			t.Fatal("MATINEE_TEST_VIEWERS must be between 1 and 8")
		}
	}
	encoder := os.Getenv("MATINEE_TEST_ENCODER")
	if encoder == "" {
		encoder = "software"
	}
	if encoder != "software" && encoder != "nvenc" {
		t.Fatal("MATINEE_TEST_ENCODER must be software or nvenc")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	input := os.Getenv("MATINEE_TEST_MEDIA")
	var burnSubtitleIndex *int
	if value := os.Getenv("MATINEE_TEST_BURN_SUBTITLE_INDEX"); value != "" {
		index, err := strconv.Atoi(value)
		if err != nil || index < 0 {
			t.Fatal("MATINEE_TEST_BURN_SUBTITLE_INDEX must be an absolute subtitle stream index")
		}
		burnSubtitleIndex = &index
	}
	if input == "" {
		input = filepath.Join(t.TempDir(), "fixture.mkv")
		if err := ffmpegrun.Run(ctx, ffmpeg, []string{
			"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000", "-t", "120",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-threads", "1", "-g", "50",
			"-c:a", "aac", "-y", input,
		}, ffmpegrun.Playback); err != nil {
			t.Fatal(err)
		}
	}
	m := NewManager(ManagerConfig{
		FFmpegPath: ffmpeg, FFprobePath: ffprobe, CacheDir: t.TempDir(),
		SegmentDuration: 2, MaxConcurrentJobs: 2, MaxLiveWriters: viewers,
		AheadHigh: 4, AheadLow: 2, SeekThreshold: 6,
		HWProbe: encoder == "nvenc",
	})
	t.Cleanup(func() {
		drain, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		m.Shutdown(drain)
		if m.liveWriters.Load() != 0 || drain.Err() != nil {
			t.Errorf("writers did not drain within 5 seconds, reservations=%d", m.liveWriters.Load())
		}
	})
	preference := m.SetEncoderPreference(encoder)
	if preference.Rejected || encoder == "nvenc" && preference.Applied != HWNVENC {
		t.Fatalf("requested encoder unavailable: %+v", preference)
	}
	m.SetSoftwarePreset("auto")
	t.Logf("Viewers=%d encoder=%s preset=%s threads=%d input=%s", viewers, preference.Applied, m.softwarePreset(), m.ffmpegThreads, filepath.Base(input))
	for _, class := range []ffmpegrun.WorkClass{ffmpegrun.Download, ffmpegrun.Analysis} {
		workCtx, stop := context.WithCancel(ctx)
		ready, done := make(chan struct{}), make(chan error, 1)
		args := []string{"-v", "error", "-nostats", "-re", "-stream_loop", "-1", "-i", input, "-threads", "1"}
		if class == ffmpegrun.Download {
			args = append(args, "-an", "-c:v", "libx264", "-preset", "ultrafast")
		} else {
			args = append(args, "-vn", "-c:a", "pcm_s16le")
		}
		args = append(args, "-progress", "pipe:1", "-f", "null", "-")
		go func() {
			done <- ffmpegrun.ScanOutput(workCtx, ffmpeg, args, class, func(reader io.Reader) error {
				scanner := bufio.NewScanner(reader)
				announced := false
				for scanner.Scan() {
					if !announced && strings.HasPrefix(scanner.Text(), "progress=") {
						close(ready)
						announced = true
					}
				}
				return scanner.Err()
			})
		}()
		t.Cleanup(func() {
			stop()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("background class %d stopped unexpectedly: %v", class, err)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("background class %d did not drain", class)
			}
		})
		select {
		case <-ready:
		case err := <-done:
			done <- err
			t.Fatalf("background class %d exited before reporting progress: %v", class, err)
		case <-time.After(10 * time.Second):
			t.Fatal("background encoder did not report progress within 10 seconds")
		case <-ctx.Done():
			t.Fatal("background encoder did not start")
		}
	}
	var sessions []*Session
	for i := range viewers {
		sess, err := m.CreateSession(ctx, SessionOptions{FileID: "fixture", UserID: fmt.Sprint(i), InputPath: input, MaxHeight: 1080, BurnSubtitleIndex: burnSubtitleIndex})
		if err != nil {
			t.Fatal(err)
		}
		if sess.Duration < 90 || len(sess.Audios) < 2 {
			t.Fatal("fixture needs at least 90 seconds of video and two audio tracks")
		}
		if sess.Remux {
			t.Fatal("load test must transcode video")
		}
		if burnSubtitleIndex != nil && encoder == "nvenc" && !m.Capabilities().canBurnCUDA(sess.sourceHDR()) {
			t.Fatal("CUDA burn-in was requested but its probe did not qualify")
		}
		if i == 0 {
			video := sess.Info.PrimaryVideo()
			t.Logf("Source codec=%s size=%dx%d transfer=%s HDR=%t", video.CodecName, video.Width, video.Height, video.ColorTransfer, sess.sourceHDR().active())
		}
		sessions = append(sessions, sess)
	}
	for _, step := range []struct{ segment, audio int }{{0, 0}, {40, 0}, {20, 1}} {
		segment := step.segment
		started := time.Now()
		stepCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		type result struct {
			path string
			err  error
		}
		results := make(chan result, 2*viewers)
		for _, sess := range sessions {
			go func() {
				path, err := sess.EnsureVideoSegment(stepCtx, 0, segment)
				results <- result{path, err}
			}()
			go func() {
				path, err := sess.EnsureAudioSegment(stepCtx, step.audio, segment)
				results <- result{path, err}
			}()
		}
		var paths []string
		for range 2 * viewers {
			select {
			case got := <-results:
				if got.err != nil {
					stop()
					t.Fatalf("segment %d under background load: %v", segment, got.err)
				}
				paths = append(paths, got.path)
			case <-stepCtx.Done():
				stop()
				t.Fatalf("segment %d stalled under background load", segment)
			}
		}
		stop()
		t.Logf("%d viewers received video and audio segment %d in %s", viewers, segment, time.Since(started))
		for _, path := range paths {
			if err := ffmpegrun.Run(ctx, ffmpeg, []string{"-v", "error", "-xerror", "-i", path, "-threads", "1", "-f", "null", "-"}, ffmpegrun.Playback); err != nil {
				t.Fatalf("segment does not decode: %v", err)
			}
			info, err := Probe(ctx, ffprobe, path)
			if err != nil {
				t.Fatal(err)
			}
			if video := info.PrimaryVideo(); video != nil {
				if video.CodecName != "h264" || video.Height > 1080 || video.PixFmt != "yuv420p" {
					t.Fatalf("unexpected output video: %+v", video)
				}
				if sessions[0].sourceHDR().active() && video.ColorTransfer != "bt709" {
					t.Fatalf("HDR input did not produce BT.709 output: %s", video.ColorTransfer)
				}
			}
		}
		for _, sess := range sessions {
			if encoder == "nvenc" && sess.hwFailed.Load() {
				t.Fatal("NVENC playback fell back to software")
			}
		}
	}
}
