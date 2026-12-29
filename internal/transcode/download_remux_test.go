// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the hvc1 copy remux that replaces an hev1 original in offline downloads

package transcode

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestOriginalNeedsRetag(t *testing.T) {
	video := func(codec, tag string) *MediaInfo {
		return &MediaInfo{Streams: []Stream{
			{Index: 0, CodecType: "video", CodecName: codec, CodecTag: tag},
			{Index: 1, CodecType: "audio", CodecName: "aac"},
		}}
	}
	cases := []struct {
		name string
		info *MediaInfo
		want bool
	}{
		{"hevc tagged hev1 is never sent unchanged", video("hevc", "hev1"), true},
		{"hevc tagged hvc1 goes out as it is", video("hevc", "hvc1"), false},
		{"hevc in matroska carries no tag to fix", video("hevc", "[0][0][0][0]"), false},
		{"h264 is never retagged", video("h264", "avc1"), false},
		{"unprobed source is left alone", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := OriginalNeedsRetag(tc.info); got != tc.want {
				t.Errorf("OriginalNeedsRetag = %v, want %v", got, tc.want)
			}
		})
	}
}

func containsRun(args []string, run ...string) bool {
	for i := 0; i+len(run) <= len(args); i++ {
		if slices.Equal(args[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

func TestRemuxCopiesEveryAudioTrackAndRetagsTheVideo(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "hevc", CodecTag: "hev1", PixFmt: "yuv420p", Profile: "Main", Height: 1080},
		{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2, Language: "ger", Default: true},
		{Index: 2, CodecType: "audio", CodecName: "ac3", Channels: 6, Language: "eng"},
		{Index: 3, CodecType: "subtitle", CodecName: "subrip", Language: "ger"},
	}}
	plan := planDownload(info, DownloadVariant{Remux: true})
	if plan != (downloadPlan{copyVideo: true, copyAudio: true, allAudio: true}) {
		t.Fatalf("remux plan = %+v, want every stream copied", plan)
	}
	job := downloadJob{
		caps: caps(HWNone), info: info, inputPath: "/media/film.mp4", audioMap: "0:1",
		height: 1080, bitrate: 6000, progressPath: "/cache/film.progress", part: "/cache/film.mp4.part",
	}
	args := job.args(plan, false, "")
	for _, run := range [][]string{
		{"-map", "0:v:0", "-map", "0:a"},
		{"-c:v", "copy", "-tag:v", "hvc1"},
		{"-c:a", "copy", "-sn"},
	} {
		if !containsRun(args, run...) {
			t.Errorf("the remux lacks %q: %q", run, args)
		}
	}
	if args[len(args)-1] != job.part {
		t.Errorf("the output is not the last argument: %q", args)
	}
	if single := planDownload(info, DownloadVariant{}); single.allAudio {
		t.Errorf("the one-track plan maps every audio track: %+v", single)
	}
}

func TestDownloadsNeverCarrySubtitles(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264", PixFmt: "yuv420p", Profile: "High", Level: 41, Height: 1080},
		{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
		{Index: 2, CodecType: "subtitle", CodecName: "mov_text", Language: "eng"},
	}}
	job := downloadJob{caps: caps(HWNone), info: info, inputPath: "/media/film.mkv", audioMap: "0:a:0?", height: 1080, bitrate: 6000, part: "/cache/film.mp4.part"}
	for _, plan := range []downloadPlan{{}, {copyVideo: true}, {copyAudio: true}, {copyVideo: true, copyAudio: true, allAudio: true}} {
		args := job.args(plan, false, "")
		if !slices.Contains(args, "-sn") || slices.Contains(args, "-c:s") {
			t.Errorf("the %s render maps subtitles into the mp4: %q", plan.mode(), args)
		}
	}
}

// Stands in for ffmpeg, logs every call and fails a call that has the argument in DOWNLOAD_TEST_FAIL
const failingFFmpeg = `#!/bin/sh
printf '%s\n' "$*" >> "$DOWNLOAD_TEST_LOG"
for arg do [ "$arg" = "$DOWNLOAD_TEST_FAIL" ] && exit 1; done
for output do :; done
printf video > "$output"
`

func TestAFailedRemuxFallsBackToTheOneTrackRender(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	base := t.TempDir()
	bin, log := filepath.Join(base, "ffmpeg"), filepath.Join(base, "calls")
	t.Setenv("DOWNLOAD_TEST_LOG", log)
	t.Setenv("DOWNLOAD_TEST_FAIL", "0:a")
	if err := os.WriteFile(bin, []byte(failingFFmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	info := &MediaInfo{Duration: 60, Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "hevc", CodecTag: "hev1", PixFmt: "yuv420p", Profile: "Main", Height: 1080},
		{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
		{Index: 2, CodecType: "audio", CodecName: "truehd", Channels: 8},
	}}
	source := filepath.Join(base, "film.mp4")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	variant := DownloadVariant{Remux: true}
	if err := generateDownloadMP4(t.Context(), caps(HWNone), bin, base, "film", source, variant, info); err != nil {
		t.Fatalf("the download failed: %v", err)
	}
	if _, _, ok := DownloadReady(base, "film", source, variant); !ok {
		t.Fatal("no finished artifact under the remux key")
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(calls) != 2 {
		t.Fatalf("ffmpeg ran %d times, want the remux and one fallback: %q", len(calls), calls)
	}
	if final := strings.Fields(calls[1]); slices.Contains(final, "0:a") || !containsRun(final, "-c:v", "copy", "-tag:v", "hvc1") {
		t.Errorf("the fallback does not copy the retagged video with one audio track: %q", final)
	}
}
