// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sources the GPU refuses to decode, encoders that hang and sources nothing can encode, with a script in place of ffmpeg

package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Stderr of the bundled ffmpeg on a Tesla T4, shortened to the lines that differ
var refusedDecodes = map[string]string{
	"av1":        "[av1 @ 0x1] Your platform doesn't support hardware accelerated AV1 decoding.\n[av1 @ 0x1] Failed to get pixel format.",
	"h264 10bit": "[h264 @ 0x1] Failed setup for format cuda: hwaccel initialisation returned error.\n[vf#0:0 @ 0x2] Error reinitializing filters!\n[vost#0:0/h264_nvenc @ 0x3] Could not open encoder before EOF\n[out#0/hls @ 0x4] Nothing was written into output file, because at least one of its streams received no packets.",
	"divx 3":     "Impossible to convert between the formats supported by the filter 'graph -1 input from stream 0:0' and the filter 'auto_scale_0'\n[vf#0:0 @ 0x1] Error reinitializing filters!\n[vost#0:0/h264_nvenc @ 0x2] Could not open encoder before EOF\n[out#0/hls @ 0x3] Nothing was written into output file, because at least one of its streams received no packets.",
}

func TestARefusedDecodeIsNeitherTheEndOfTheTrackNorABrokenEncoder(t *testing.T) {
	for name, stderr := range refusedDecodes {
		err := errors.New("ffmpeg writer failed: exit status 218 (" + stderr + ")")
		if inputExhausted(err) {
			t.Errorf("%s reads as the end of the track", name)
		}
		if !decodeRefused(err) {
			t.Errorf("%s is not recognised as a refused decode", name)
		}
	}
	// Seeking past the last frame prints the conversion line as well, with another ending
	pastEnd := errors.New("ffmpeg writer failed: exit status 234 (Impossible to convert between the formats supported by the filter 'graph 0 input from stream 0:0' and the filter 'auto_scale_0'\n" +
		"Error initializing filters\n[vost#0:0/h264_nvenc @ 0x1] Could not open encoder before EOF)")
	if decodeRefused(pastEnd) || !inputExhausted(pastEnd) {
		t.Error("a seek past the end no longer reads as the end of the track")
	}
}

func TestARefusedDecodeKeepsTheEncodeOnTheGPU(t *testing.T) {
	deep, plain := &Stream{PixFmt: "yuv420p10le"}, &Stream{PixFmt: "yuv420p"}
	cases := []struct {
		name       string
		caps       *Capabilities
		hdr        hdrInfo
		upload     string
		want, deny string
	}{
		{"nvenc", caps(HWNVENC), sdrSource, uploadFormat(deep), "format=p010le,hwupload_cuda,scale_cuda=-2:720:format=yuv420p", "-hwaccel"},
		{"nvenc 8 bit", caps(HWNVENC), sdrSource, uploadFormat(plain), "format=nv12,hwupload_cuda,scale_cuda", "-hwaccel"},
		{"nvenc hdr", caps(HWNVENC, "tonemap_cuda"), taggedPQSource, uploadFormat(deep), "format=p010le,hwupload_cuda,scale_cuda=-2:720,tonemap_cuda", "-hwaccel"},
		{"nvenc hdr without the filter", caps(HWNVENC), taggedPQSource, uploadFormat(deep), "zscale", "hwdownload"},
		{"qsv", caps(HWQSV, "scale_qsv"), sdrSource, uploadFormat(deep), "scale=-2:720:flags=bicubic,format=nv12,hwupload", "-hwaccel"},
		{"vaapi", caps(HWVAAPI, "scale_vaapi"), sdrSource, uploadFormat(plain), "scale=-2:720:flags=bicubic,format=nv12,hwupload", "-hwaccel"},
	}
	for _, c := range cases {
		plan := planVideoEncode(c.caps, "veryfast", 720, 3000, true, c.hdr, nil, c.upload)
		args := joined(append(append([]string{}, plan.input...), plan.output...))
		if !plan.hardware || !strings.Contains(args, "-c:v "+h264Encoder(c.caps.Selected)) {
			t.Errorf("%s left the GPU: %s", c.name, args)
		}
		if !strings.Contains(args, c.want) || strings.Contains(args, c.deny) {
			t.Errorf("%s has the wrong graph, want %q and no %q: %s", c.name, c.want, c.deny, args)
		}
	}
}

// Writes the segment a plan asks for, and answers a GPU decode or every GPU plan the way the case tells it to
const fakeEncoder = `#!/bin/sh
echo run >> "$FAKE_LOG"
case "$FAKE_MODE $*" in
  *"broken "*) echo 'Invalid data found when processing input' >&2; exit 1 ;;
  "refuse "*"-hwaccel cuda"*) while :; do echo "[av1 @ 0x1] Your platform doesn't support hardware accelerated AV1 decoding." >&2; done ;;
  "silent "*h264_nvenc*) exec sleep 60 ;;
esac
prev=
for arg do
  [ "$prev" = -start_number ] && number=$arg
  [ "$prev" = -hls_segment_filename ] && pattern=$arg
  prev=$arg
done
if [ -n "$pattern" ]; then
  printf video > "$(printf "$pattern" "$number")"
  read signal
else
  printf video > "$prev"
fi
`

func fakeEncoderSession(t *testing.T, m *Manager, mode, id string) *Session {
	t.Helper()
	t.Setenv("FAKE_MODE", mode)
	sess := m.newTestSession(t, id, time.Now())
	sess.Info = &MediaInfo{Streams: []Stream{{CodecType: "video", CodecName: "av1", PixFmt: "yuv420p10le", Width: 1920, Height: 1080, FrameRate: 24}}}
	sess.Variants = []Variant{{Name: "v0", Height: 720, BitrateKbps: 3000}}
	sess.SegmentDuration, sess.SegmentCount = 4, 100
	t.Cleanup(func() { m.Remove(id) })
	return sess
}

func fakeEncoderManager(t *testing.T) (*Manager, func() int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	m := newTestManager(t)
	m.ffmpegThreads = 2
	m.cfg.MaxLiveWriters, m.cfg.SeekThreshold, m.cfg.AheadHigh = 4, 20, 16
	log := filepath.Join(t.TempDir(), "runs")
	t.Setenv("FAKE_LOG", log)
	m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte(fakeEncoder), 0o755); err != nil {
		t.Fatal(err)
	}
	m.effCaps.Store(caps(HWNVENC))
	return m, func() int {
		data, _ := os.ReadFile(log)
		return strings.Count(string(data), "run")
	}
}

func firstSegment(t *testing.T, sess *Session, limit time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	_, err := sess.EnsureVideoSegment(ctx, 0, 0)
	return err
}

func TestASourceTheGPUCannotDecodeStartsWithinSeconds(t *testing.T) {
	m, runs := fakeEncoderManager(t)
	sess := fakeEncoderSession(t, m, "refuse", "first")
	if err := firstSegment(t, sess, 10*time.Second); err != nil {
		t.Fatalf("no first segment: %v", err)
	}
	if sess.hwFailed.Load() || !sess.decodeInSW.Load() {
		t.Error("the encode should stay on the GPU while only the decode moves")
	}
	if got := sess.videoSegmentCount(); got != 100 {
		t.Errorf("the grid shrank to %d segments", got)
	}
	m.Remove("first")

	before := runs()
	next := fakeEncoderSession(t, m, "refuse", "second")
	if next.uploadFormat() != "p010le" {
		t.Error("the next session asks the GPU to decode the same format again")
	}
	if err := firstSegment(t, next, 10*time.Second); err != nil {
		t.Fatalf("no first segment in the second session: %v", err)
	}
	if extra := runs() - before; extra > 2 {
		t.Errorf("the second session needed %d encoder runs, want the landing segment and the writer", extra)
	}
}

func TestASilentHardwareEncoderHandsOverToSoftware(t *testing.T) {
	limit := hwFirstOutput
	hwFirstOutput = time.Second
	t.Cleanup(func() { hwFirstOutput = limit })
	m, _ := fakeEncoderManager(t)
	sess := fakeEncoderSession(t, m, "silent", "silent")
	if err := firstSegment(t, sess, 15*time.Second); err != nil {
		t.Fatalf("no first segment: %v", err)
	}
	if !sess.hwFailed.Load() {
		t.Error("the hanging encoder is still trusted")
	}
}

func TestASourceNothingCanEncodeIsReportedInsteadOfWaitedFor(t *testing.T) {
	m, runs := fakeEncoderManager(t)
	sess := fakeEncoderSession(t, m, "broken", "broken")
	err := firstSegment(t, sess, 20*time.Second)
	if !errors.Is(err, ErrTranscodeFailed) || !strings.Contains(err.Error(), "Invalid data") {
		t.Fatalf("got %v, want the failure with the reason of the encoder", err)
	}
	tried := runs()
	if err := firstSegment(t, sess, time.Second); !errors.Is(err, ErrTranscodeFailed) || runs() != tried {
		t.Errorf("a second request started the encoder again: %v", err)
	}
}

func TestADownloadOfASourceTheGPUCannotDecodeRendersInOneExtraRun(t *testing.T) {
	m, runs := fakeEncoderManager(t)
	t.Setenv("FAKE_MODE", "refuse")
	base := t.TempDir()
	source := filepath.Join(base, "film.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info := &MediaInfo{Duration: 120, Streams: []Stream{{CodecType: "video", CodecName: "av1", PixFmt: "yuv420p10le", Height: 1080, Width: 1920}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := generateDownloadMP4(ctx, caps(HWNVENC), m.cfg.FFmpegPath, base, "film", source, DownloadVariant{MaxHeight: 720}, info); err != nil {
		t.Fatal(err)
	}
	if got := runs(); got != 2 {
		t.Errorf("the render took %d runs, want the refused one and one with a software decoder", got)
	}
}

// Players still have requests on their way when they give a session back
func TestARemovedSessionStaysRemoved(t *testing.T) {
	m := newTestManager(t)
	m.newTestSession(t, "gone", time.Now())
	m.Remove("gone")
	if _, err := m.ResurrectSession(context.Background(), "gone", SessionOptions{}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("a removed session came back: %v", err)
	}
}

// Runs every format the GPU may refuse through the real encoder, from the landing segment to the writer behind it
func TestFFmpegStartsSourcesTheGPURefuses(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG to encode real sources, and MATINEE_TEST_GPU to do it on the GPU")
	}
	backends := burnTestBackends(t, ffmpeg)
	backend := backends[len(backends)-1]
	for _, c := range []struct{ codec, pixFmt, file string }{
		{"libsvtav1", "yuv420p10le", "av1.mkv"},
		{"libx264", "yuv420p10le", "deep.mkv"},
		{"libx264", "yuv422p", "wide.mkv"},
		{"msmpeg4", "yuv420p", "divx.avi"},
		{"libx265", "yuv420p10le", "hevc.mkv"},
	} {
		t.Run(c.file, func(t *testing.T) {
			m := newTestManager(t)
			m.ffmpegThreads = 4
			m.cfg.FFmpegPath, m.cfg.MaxLiveWriters, m.cfg.SeekThreshold, m.cfg.AheadHigh = ffmpeg, 4, 20, 16
			m.effCaps.Store(backend)
			source := filepath.Join(t.TempDir(), c.file)
			runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=16", "-g", "48", "-c:v", c.codec, "-pix_fmt", c.pixFmt, source)
			info, err := Probe(t.Context(), filepath.Join(filepath.Dir(ffmpeg), "ffprobe"), source)
			if err != nil {
				t.Fatal(err)
			}
			sess := m.newTestSession(t, c.file, time.Now())
			t.Cleanup(func() { m.Remove(c.file) })
			sess.Info, sess.InputPath = info, source
			sess.Variants = []Variant{{Name: "v0", Height: 480, BitrateKbps: 2000}}
			sess.SegmentDuration, sess.SegmentCount = 4, 4
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			started := time.Now()
			for _, segment := range []int{2, 3} {
				if _, err := sess.EnsureVideoSegment(ctx, 0, segment); err != nil {
					t.Fatalf("segment %d: %v", segment, err)
				}
			}
			if backend.Selected == HWNVENC && sess.hwFailed.Load() {
				t.Error("the encode left the GPU")
			}
			t.Logf("two segments after %s, software decode %v", time.Since(started).Round(time.Millisecond), sess.decodeInSW.Load())
		})
	}
}
