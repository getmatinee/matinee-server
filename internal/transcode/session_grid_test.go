// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for segment grids, tracks that end early and encoder switches

package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The container duration follows the longest track, so the last uniform segment can start past the final frame
func TestVideoSegmentsUntilStopsAtTheLastFrame(t *testing.T) {
	cases := []struct {
		name    string
		lastPTS float64
		count   int
		want    int
	}{
		{"video ends inside the last container segment", 2599.972, 651, 650},
		{"video runs to the container end", 2600.1, 651, 651},
		{"last frame exactly on a boundary still opens a segment", 2600.0, 651, 651},
		{"unknown end keeps the container grid", 0, 651, 651},
		{"video far shorter than the container", 100.0, 651, 26},
		{"a single frame is one segment", 0.04, 651, 1},
	}
	for _, tc := range cases {
		if got := segmentsUntil(tc.lastPTS, 4, tc.count); got != tc.want {
			t.Errorf("%s: segmentsUntil(%v) = %d, want %d", tc.name, tc.lastPTS, got, tc.want)
		}
	}
}

func TestVideoPlaylistEndsWithTheLastFrame(t *testing.T) {
	sess := &Session{Duration: 2600.128, SegmentDuration: 4, SegmentCount: 651, videoLastPTS: 2597.5,
		Info: &MediaInfo{Streams: []Stream{{CodecType: "video", CodecName: "h264", FrameRate: 25}}}}
	durations := sess.VideoSegmentDurations()
	if len(durations) != 650 {
		t.Fatalf("video playlist has %d segments, want 650", len(durations))
	}
	// The last frame at 2597.5 shows for 40 ms, so the segment that started at 2596 runs 1.54 s
	if last := durations[649]; last < 1.539 || last > 1.541 {
		t.Errorf("the last video segment runs %.3fs, want 1.540", last)
	}
	if durations[648] != 4 {
		t.Errorf("the segment before the last runs %.3fs, want the full 4", durations[648])
	}
	if len(sess.AudioSegmentDurations()) != 651 {
		t.Error("an audio track whose end the probe did not reach must keep the container's last segment")
	}
	if sess.videoSegmentCount() != 650 {
		t.Errorf("videoSegmentCount = %d, want 650", sess.videoSegmentCount())
	}
}

// The subtitle track runs to 82 s and stretches the container, yet no audio or subtitle segment may be promised past the sound and picture
func TestEveryPlaylistEndsWithItsOwnTrack(t *testing.T) {
	cases := []struct {
		name                               string
		audioLastPTS, audioEnd             float64
		wantVideo, wantAudio, wantSubtitle int
		wantAudioLast                      float64
	}{
		{"audio and video end together long before the container", 29.977, 30.0, 8, 8, 8, 2.0},
		{"audio outlasts the video by three segments", 41.98, 42.0, 8, 11, 11, 2.0},
		{"an audio end the probe did not reach keeps the container grid", 0, 0, 8, 21, 21, 2.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &Session{Duration: 82, SegmentDuration: 4, SegmentCount: 21, videoLastPTS: 29.96,
				audioLastPTS: tc.audioLastPTS, audioEnd: tc.audioEnd,
				Info: &MediaInfo{Streams: []Stream{{CodecType: "video", CodecName: "h264", FrameRate: 25}}}}
			video, audio, subtitle := sess.VideoSegmentDurations(), sess.AudioSegmentDurations(), sess.SubtitleSegmentDurations()
			if len(video) != tc.wantVideo || len(audio) != tc.wantAudio || len(subtitle) != tc.wantSubtitle {
				t.Fatalf("segments video %d audio %d subtitle %d, want %d %d %d", len(video), len(audio), len(subtitle), tc.wantVideo, tc.wantAudio, tc.wantSubtitle)
			}
			if last := audio[len(audio)-1]; last < tc.wantAudioLast-0.001 || last > tc.wantAudioLast+0.001 {
				t.Errorf("the last audio segment runs %.3fs, want %.3f", last, tc.wantAudioLast)
			}
		})
	}
}

// Packets of a track the session does not play, here the subtitle at 82 s, must not move any end
func TestParseTrackEndsReadsOnlyThePlayedTracks(t *testing.T) {
	out := strings.Join([]string{
		"stream_index=0|pts_time=29.920000|duration_time=0.040000",
		"stream_index=1|pts_time=29.954000|duration_time=0.023000",
		"stream_index=0|pts_time=29.960000|duration_time=0.040000",
		"stream_index=1|pts_time=29.977000|duration_time=0.023000",
		"stream_index=2|pts_time=78.000000|duration_time=4.000000",
		"stream_index=3|pts_time=81.000000|duration_time=0.021000",
		"stream_index=1|pts_time=N/A|duration_time=0.023000",
		"",
	}, "\n")
	ends := parseTrackEnds(out, 0, []int{1})
	if ends.videoLastPTS != 29.96 || ends.audioLastPTS != 29.977 || ends.audioEnd < 29.9999 || ends.audioEnd > 30.0001 {
		t.Errorf("parseTrackEnds = %+v, want video 29.96, audio 29.977 ending at 30", ends)
	}
	if other := parseTrackEnds(out, 0, []int{3}); other.audioLastPTS != 81 {
		t.Errorf("the session's second audio track was not read: %+v", other)
	}
}

// The writer's ffmpeg finds the audio's end after segment 7 whether it starts at 0 or past the end
func TestAudioSegmentPastTheEndAnswersAtOnce(t *testing.T) {
	cases := []struct {
		name  string
		first int
	}{
		{"after a writer that ran to the end", 0},
		{"from a writer launched past the end", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			runs := filepath.Join(bin, "runs")
			script := "#!/bin/sh\necho \"$*\" >> " + runs + "\nstart=0\npattern=\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    -start_number) start=$2; shift ;;\n    -hls_segment_filename) pattern=$2; shift ;;\n  esac\n  shift\ndone\ni=$start\nwhile [ $i -lt 8 ]; do printf ts > \"$(printf \"$pattern\" $i)\"; i=$((i+1)); done\n"
			if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			keepRenderGateOpen(t)
			m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "ffmpeg"), FFprobePath: filepath.Join(bin, "missing-ffprobe")})
			t.Cleanup(func() { m.Shutdown(context.Background()) })
			sess, err := m.CreateSession(context.Background(), SessionOptions{
				FileID: "file", InputPath: filepath.Join(bin, "film.mkv"),
				Info: &MediaInfo{Duration: 82, Streams: []Stream{
					{Index: 0, CodecType: "video", CodecName: "h264", Width: 640, Height: 360, FrameRate: 25},
					{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if tc.first >= 0 {
				if _, err := sess.EnsureAudioSegment(ctx, 0, tc.first); err != nil {
					t.Fatalf("segment %d: %v", tc.first, err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for sess.audioWriter(0).isRunning() && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
			}
			started := time.Now()
			_, err = sess.EnsureAudioSegment(ctx, 0, 8)
			if !errors.Is(err, ErrSegmentPastEnd) {
				t.Fatalf("segment 8 answered %v after %s, want the end of the track", err, time.Since(started).Round(time.Millisecond))
			}
			if elapsed := time.Since(started); elapsed > 3*time.Second {
				t.Errorf("the answer took %s", elapsed)
			}
			log, _ := os.ReadFile(runs)
			if n := strings.Count(string(log), "-hls_segment_filename"); n != 1 {
				t.Errorf("the writer ran %d times, want once", n)
			}
		})
	}
}

func TestCapVideoSegmentsOnlyTightens(t *testing.T) {
	sess := &Session{SegmentDuration: 4, SegmentCount: 651}
	sess.capVideoSegments(650)
	if got := sess.videoSegmentCount(); got != 650 {
		t.Fatalf("after the cap at 650 the count is %d", got)
	}
	sess.capVideoSegments(651)
	if got := sess.videoSegmentCount(); got != 650 {
		t.Errorf("a later cap loosened the count to %d", got)
	}
	sess.capVideoSegments(640)
	if got := sess.videoSegmentCount(); got != 640 {
		t.Errorf("an earlier cap did not tighten the count, got %d", got)
	}
	sess.capVideoSegments(0)
	if got := sess.videoSegmentCount(); got != 1 {
		t.Errorf("a cap at zero must leave one segment, got %d", got)
	}
}

func TestInputExhaustedRecognisesTheEmptyTail(t *testing.T) {
	tail := errors.New("ffmpeg writer failed: exit status 234 ([enc:h264_nvenc @ 0x1] Could not open encoder before EOF\n[out#0/hls @ 0x2] Nothing was written into output file, because at least one of its streams received no packets.)")
	if !inputExhausted(tail) {
		t.Error("the empty-tail failure must not read as a broken encoder")
	}
	if inputExhausted(errors.New("ffmpeg writer failed: exit status 1 (Cannot load libnvidia-encode.so.1)")) {
		t.Error("a real encoder failure must not read as an empty tail")
	}
	// Dying CUDA filters leave the encoder with no frame, so they print the empty-tail lines too
	brokenPipeline := errors.New("ffmpeg writer failed: exit status 187 ([mpeg4 @ 0x1] warning: first frame is no keyframe\n" +
		"[Parsed_scale_cuda_0 @ 0x2] cu->cuTexObjectCreate failed -> CUDA_ERROR_INVALID_VALUE: invalid argument\n" +
		"[vf#0:0 @ 0x3] Error while filtering: Generic error in an external library\n" +
		"[vost#0:0/h264_nvenc @ 0x4] Could not open encoder before EOF\n" +
		"[out#0/hls @ 0x5] Nothing was written into output file, because at least one of its streams received no packets.)")
	if inputExhausted(brokenPipeline) {
		t.Error("a hardware pipeline that broke must not read as an empty tail")
	}
	if !hardwarePipelineFailed(brokenPipeline) || hardwarePipelineFailed(tail) {
		t.Error("only the answer that blames an external library counts as a hardware failure")
	}
	if inputExhausted(nil) {
		t.Error("no error is not an exhausted input")
	}
}

func TestEncoderSwitchesAreRecordedOncePerSegment(t *testing.T) {
	m := newTestManager(t)
	// Hosts with four cores or fewer start at the fastest preset and have none left to switch to
	m.SetSoftwarePreset(defaultSoftwarePreset)
	sess := m.newTestSession(t, "switches", time.Now())
	sess.SegmentCount = 700

	if !sess.degradePreset(120) {
		t.Fatal("the first degrade must find a faster preset")
	}
	sess.noteHWFailure(650, errors.New("boom"), []string{"-c:v", "h264_nvenc"}, "")
	sess.noteHWFailure(660, errors.New("again"), nil, "")
	sess.noteEncoderSwitch(120)
	sess.noteEncoderSwitch(0)

	if got := sess.EncoderSwitches(); !slices.Equal(got, []int{120, 650}) {
		t.Errorf("EncoderSwitches = %v, want [120 650]", got)
	}
	if !sess.hwFailed.Load() {
		t.Error("the hardware failure must latch the session onto software")
	}
}

func TestDegradeStopsAtTheFloorWithoutRecordingASwitch(t *testing.T) {
	m := newTestManager(t)
	sess := m.newTestSession(t, "floor", time.Now())
	sess.SegmentCount = 100
	for i := 0; sess.degradePreset(10 + i); i++ {
		if i > len(softwarePresets) {
			t.Fatal("degradePreset never reaches the floor")
		}
	}
	if sess.softwarePreset() != softwarePresets[len(softwarePresets)-1] {
		t.Errorf("the ladder ends at %s", sess.softwarePreset())
	}
	before := sess.EncoderSwitches()
	if sess.degradePreset(99) {
		t.Error("a session at the floor has nothing left to trade")
	}
	if got := sess.EncoderSwitches(); !slices.Equal(got, before) {
		t.Errorf("a refused degrade recorded a switch: %v", got)
	}
}

func TestARefusedHardwareEncoderFallsBackInsteadOfEndingTheTrack(t *testing.T) {
	refused := errors.New("ffmpeg writer failed: exit status 187 (Terminating thread with return code -542398533 " +
		"(Generic error in an external library)\n[enc:h264_nvenc @ 0x1] Could not open encoder before EOF\n" +
		"[out#0/hls @ 0x2] Nothing was written into output file, because at least one of its streams received no packets.)")
	writerFor := func(sess *Session, err error) *variantWriter {
		return &variantWriter{sess: sess, usedHW: true, lastErr: err, lastLaunch: time.Now(), startSeg: 0}
	}

	manager := &Manager{cfg: ManagerConfig{SeekThreshold: 20, FFmpegPath: "/nonexistent/ffmpeg"}}
	sess := &Session{ID: "refused", manager: manager, SegmentDuration: 4, SegmentCount: 651}
	if err := writerFor(sess, refused).ensureRunningFor(0); errors.Is(err, ErrSegmentPastEnd) {
		t.Errorf("a refused encoder reported the end of the track: %v", err)
	}
	if !sess.hwFailed.Load() {
		t.Error("the session did not switch to software after the GPU refused")
	}
	if got := sess.videoSegmentCount(); got != 651 {
		t.Errorf("the grid shrank to %d segments after a GPU failure", got)
	}

	short := &Session{ID: "short", manager: manager, SegmentDuration: 4, SegmentCount: 651}
	tail := errors.New("ffmpeg writer failed: exit status 234 ([enc:h264_nvenc @ 0x1] Could not open encoder before EOF\n" +
		"[out#0/hls @ 0x2] Nothing was written into output file, because at least one of its streams received no packets.)")
	if err := writerFor(short, tail).ensureRunningFor(0); err == nil {
		t.Fatal("a track that ends at the seek position must report it")
	}
	if got := short.videoSegmentCount(); got != 1 {
		t.Errorf("an empty tail left %d segments, want the grid capped", got)
	}
	if short.hwFailed.Load() {
		t.Error("an empty tail must not blame the encoder")
	}
}
