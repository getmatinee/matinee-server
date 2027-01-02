// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for sources that break off, encoders that hang and a cache volume without room

package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// Stands in for ffmpeg, where body runs for segments only, with the segment number in i and the file name pattern of a writer or the one file of a single segment in out
func shortEncoder(t *testing.T, dir string, body string) string {
	t.Helper()
	script := `#!/bin/sh
i=0
out=
single=1
while [ $# -gt 0 ]; do
  case "$1" in
    -ss) [ "$i" = 0 ] && i=$(( ${2%%.*} / 4 )); shift ;;
    -start_number) i=$2; shift ;;
    -hls_segment_filename) out=$2; single=; shift ;;
    *) [ -n "$single" ] && out=$1 ;;
  esac
  shift
done
case "$out" in *seg-*) ;; *) exit 0 ;; esac
` + body
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

const writesEight = `[ $i -ge 8 ] && { echo "Nothing was written into output file" >&2; exit 234; }
[ -n "$single" ] && { printf ts > "$out"; exit 0; }
while [ $i -lt 8 ]; do printf ts > "$(printf "$out" $i)"; i=$((i+1)); done
`

func damageSession(t *testing.T, ffmpeg string, duration float64) (*Manager, *Session) {
	t.Helper()
	keepRenderGateOpen(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "film.mkv")
	if err := os.WriteFile(source, []byte("film"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: ffmpeg, FFprobePath: filepath.Join(dir, "missing-ffprobe")})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	sess, err := m.CreateSession(context.Background(), SessionOptions{
		FileID: "file", InputPath: source,
		Info: &MediaInfo{Duration: duration, Streams: []Stream{
			{Index: 0, CodecType: "video", CodecName: "mpeg4", Width: 640, Height: 360, FrameRate: 25},
			{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, sess
}

func askVideo(t *testing.T, sess *Session, segIdx int) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := sess.EnsureVideoSegment(ctx, 0, segIdx)
	return err
}

func TestAFileThatBreaksOffIsNotTheEndOfTheFilm(t *testing.T) {
	m, sess := damageSession(t, shortEncoder(t, t.TempDir(), writesEight), 3600)
	if err := askVideo(t, sess, 0); err != nil {
		t.Fatalf("the part before the damage must play: %v", err)
	}
	if err := askVideo(t, sess, 400); !errors.Is(err, ErrSourceDamaged) {
		t.Fatalf("a segment past the damage answered %v, want the damaged source", err)
	}
	if err := askVideo(t, sess, 8); !errors.Is(err, ErrSourceDamaged) {
		t.Fatalf("the first missing segment answered %v, want the damaged source", err)
	}
	at, known := m.KnownDamage(sess.InputPath)
	if want := sess.segmentStart(8); !known || at != want {
		t.Errorf("the next session hears of damage at %v (%v), want %v", at, known, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := sess.EnsureAudioSegment(ctx, 0, 400); !errors.Is(err, ErrSourceDamaged) {
		t.Errorf("the sound past the damage answered %v", err)
	}
	if err := os.WriteFile(sess.InputPath, []byte("a whole film"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, known := m.KnownDamage(sess.InputPath); known {
		t.Error("a replaced file still counts as damaged")
	}
}

// Without an index ffprobe answers a question about the end with the last packets that exist
func TestACutOffFileKeepsItsStatedLength(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		packets      string
		segments     int
		damagedAt    float64
	}{
		{"a file cut in the middle", "matroska,webm", "stream_index=0|pts_time=31.96|duration_time=0.04\nstream_index=1|pts_time=31.98|duration_time=0.02", 900, 31.96},
		{"subtitles that reach the stated end", "matroska,webm", "stream_index=0|pts_time=31.96|duration_time=0.04\nstream_index=2|pts_time=3598|duration_time=2", 8, 0},
		{"a container that only estimates its length", "mpegts", "stream_index=0|pts_time=31.96|duration_time=0.04", 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepRenderGateOpen(t)
			dir := t.TempDir()
			source, probe := filepath.Join(dir, "film.mkv"), filepath.Join(dir, "ffprobe")
			if err := os.WriteFile(source, []byte("film"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(probe, []byte("#!/bin/sh\ncat <<'END'\n"+tc.packets+"\nEND\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: shortEncoder(t, dir, writesEight), FFprobePath: probe})
			t.Cleanup(func() { m.Shutdown(context.Background()) })
			sess, err := m.CreateSession(context.Background(), SessionOptions{FileID: "file", InputPath: source, Info: &MediaInfo{Duration: 3600, FormatName: tc.format, Streams: []Stream{
				{Index: 0, CodecType: "video", CodecName: "mpeg4", Width: 640, Height: 360, FrameRate: 25},
				{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			if got := sess.videoSegmentCount(); got != tc.segments {
				t.Errorf("the playlist has %d segments, want %d", got, tc.segments)
			}
			if at, _ := m.KnownDamage(source); at != tc.damagedAt {
				t.Errorf("damage known at %v, want %v", at, tc.damagedAt)
			}
			if tc.damagedAt > 0 {
				if err := askVideo(t, sess, 8); !errors.Is(err, ErrSourceDamaged) {
					t.Errorf("the first segment behind the cut answered %v", err)
				}
			}
		})
	}
}

func TestAShortTailIsTheEndOfTheFilm(t *testing.T) {
	for _, tc := range []struct {
		name                string
		duration            float64
		videoLast, audioEnd float64
		damaged             bool
	}{
		{"subtitles outlast the picture a little", 70, 0, 0, false},
		{"the sound goes on to the stated end", 3600, 0, 3599, false},
		{"the picture has packets at the stated end", 3600, 3599, 3599, true},
		{"nothing reaches the stated end", 3600, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &Session{SegmentDuration: 4, Duration: tc.duration, SegmentCount: int(tc.duration / 4), videoLastPTS: tc.videoLast, audioLastPTS: tc.audioEnd}
			sess.capVideoSegments(8)
			if _, damaged := sess.damagedAt(); damaged != tc.damaged {
				t.Errorf("damaged = %v, want %v", damaged, tc.damaged)
			}
		})
	}
}

func TestASoftwareEncoderThatHangsEndsWithAReason(t *testing.T) {
	previous := stuckAfter
	stuckAfter = time.Second
	t.Cleanup(func() { stuckAfter = previous })
	_, sess := damageSession(t, shortEncoder(t, t.TempDir(), "exec sleep 60\n"), 3600)
	started := time.Now()
	if err := askVideo(t, sess, 20); !errors.Is(err, ErrTranscodeFailed) {
		t.Fatalf("a hanging encoder answered %v after %s, want a failed conversion", err, time.Since(started).Round(time.Second))
	}
	if sess.videoWriter(0).isRunning() {
		t.Error("the hanging encoder still runs")
	}
}

func TestAWaitSpansTheRequestsOfOnePlayer(t *testing.T) {
	w := &variantWriter{}
	w.waitedLocked(3)
	w.waits[3] = segmentWait{since: time.Now().Add(-time.Minute), asked: time.Now().Add(-5 * time.Second)}
	w.waitedLocked(4)
	if got := w.waitedLocked(3); got < 50*time.Second {
		t.Errorf("a repeated request starts over at %s", got)
	}
	w.waits[3] = segmentWait{since: time.Now().Add(-time.Hour), asked: time.Now().Add(-30 * time.Minute)}
	if got := w.waitedLocked(3); got > time.Second {
		t.Errorf("a viewer who comes back later has already waited %s", got)
	}
}

func TestAFullDiskIsNotAnEncoderFailure(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	_, sess := damageSession(t, shortEncoder(t, dir, "echo run >> "+runs+"\necho 'av_interleaved_write_frame(): No space left on device' >&2\nexit 228\n"), 3600)
	if err := askVideo(t, sess, 20); !errors.Is(err, ErrStorageFull) {
		t.Fatalf("a full disk answered %v", err)
	}
	log, _ := os.ReadFile(runs)
	if n := strings.Count(string(log), "run"); n > 2 {
		t.Errorf("the encoder ran %d times on a full disk", n)
	}
	writer := sess.videoWriter(0)
	writer.mu.Lock()
	writer.running, writer.usedHW, writer.lastLaunch = false, true, time.Now()
	writer.lastErr = errors.New("ffmpeg writer failed: exit status 228 (No space left on device)")
	writer.mu.Unlock()
	if err := writer.ensureRunningFor(20); !errors.Is(err, ErrStorageFull) || sess.hwFailed.Load() {
		t.Errorf("err = %v, the GPU was blamed: %v", err, sess.hwFailed.Load())
	}
}

func TestAScanProbeDoesNotWaitForViewers(t *testing.T) {
	ffmpegrun.ConfigureLimits(1)
	t.Cleanup(func() { ffmpegrun.ConfigureLimits(3) })
	viewing, stop := context.WithCancel(context.Background())
	busy := make(chan error, 1)
	go func() { busy <- ffmpegrun.Run(viewing, "/bin/sleep", []string{"30"}, ffmpegrun.Playback) }()
	t.Cleanup(func() { stop(); <-busy })
	dir := t.TempDir()
	ffprobe := filepath.Join(dir, "ffprobe")
	if err := os.WriteFile(ffprobe, []byte("#!/bin/sh\necho '{\"format\":{\"duration\":\"12\"}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if info, err := ProbeInBackground(ctx, ffprobe, ffprobe); err != nil || info.Duration != 12 {
		t.Fatalf("the scan waited for the viewer: %v", err)
	}
	waiting, giveUp := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer giveUp()
	if _, err := Probe(waiting, ffprobe, ffprobe); err == nil {
		t.Error("the slot of the viewer was free, so this test proves nothing")
	}
}

func TestAnIdleSessionIsRebuiltUnderTheSameID(t *testing.T) {
	m, sess := damageSession(t, shortEncoder(t, t.TempDir(), writesEight), 3600)
	sess.access.Lock()
	sess.lastAccess = time.Now().Add(-24 * time.Hour)
	sess.access.Unlock()
	if reaped := m.reapExpiredSessions(time.Now()); len(reaped) != 1 {
		t.Fatalf("reaped %v", reaped)
	}
	again, err := m.ResurrectSession(context.Background(), sess.ID, SessionOptions{FileID: "file", InputPath: sess.InputPath, Info: sess.Info})
	if err != nil || again == sess {
		t.Fatalf("a paused viewer did not get the session back: %v", err)
	}
	m.Remove(sess.ID)
	if _, err := m.ResurrectSession(context.Background(), sess.ID, SessionOptions{}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("a session the player gave back returned: %v", err)
	}
	m.mu.Lock()
	m.removed[sess.ID] = time.Now().Add(-removedSessionMemory - time.Second)
	m.mu.Unlock()
	if _, err := m.ResurrectSession(context.Background(), sess.ID, SessionOptions{FileID: "file", InputPath: sess.InputPath, Info: sess.Info}); err != nil {
		t.Errorf("the memory of a session given back outlives its time: %v", err)
	}
}
