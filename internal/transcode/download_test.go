// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for offline download planning, cache keys, progress parsing and cache pruning

package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/workgroup"
)

func TestDownloadThreadLimitIncludesTheDecoder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	base := t.TempDir()
	bin, log := filepath.Join(base, "ffmpeg"), filepath.Join(base, "args")
	t.Setenv("DOWNLOAD_TEST_ARGS", log)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$DOWNLOAD_TEST_ARGS\"\nfor output do :; done\nprintf video > \"$output\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	info := &MediaInfo{Duration: 120, Streams: []Stream{{CodecType: "video", CodecName: "hevc", Height: 2160, Width: 3840}}}
	source := filepath.Join(base, "source.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := generateDownloadMP4(t.Context(), caps(HWNone), bin, base, "film", source, DownloadVariant{MaxHeight: 1080}, info); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	input := slices.Index(args, "-i")
	if input < 0 {
		t.Fatal("download has no input")
	}
	for _, side := range [][]string{args[:input], args[input+2:]} {
		i := slices.Index(side, "-threads")
		if i < 0 || i+1 >= len(side) || side[i+1] != strconv.Itoa(downloadEncodeThreads()) {
			t.Fatalf("download decoder or encoder has no configured thread limit: %v", args)
		}
	}
}

func TestDownloadProgressParsesLastOutTimeAndSpeed(t *testing.T) {
	base := t.TempDir()
	dir := DownloadDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sidecar := "frame=100\nout_time_us=30000000\nspeed=3.5x\nprogress=continue\nframe=200\nout_time_us=60000000\nspeed=12.3x\nprogress=continue\n"
	if err := os.WriteFile(filepath.Join(dir, "abc-0.progress"), []byte(sidecar), 0o644); err != nil {
		t.Fatal(err)
	}

	got := DownloadProgressStatus(base, "abc", DownloadVariant{}, 120)
	if got.Percent < 49 || got.Percent > 51 {
		t.Fatalf("expected ~50%%, got %v", got.Percent)
	}
	if got.Speed != 12.3 {
		t.Fatalf("expected last speed 12.3, got %v", got.Speed)
	}

	if got := DownloadProgressStatus(base, "missing", DownloadVariant{}, 120); got.Percent != 0 || got.Speed != 0 {
		t.Fatalf("expected zeros for missing sidecar, got %+v", got)
	}
	if got := DownloadProgressStatus(base, "abc", DownloadVariant{}, 0); got.Percent != 0 {
		t.Fatalf("expected 0%% for unknown duration, got %v", got.Percent)
	}

	// ffmpeg emits speed=N/A before the first frames. Must parse as 0
	na := "out_time_us=1000000\nspeed=N/A\nprogress=continue\n"
	if err := os.WriteFile(filepath.Join(dir, "na-0.progress"), []byte(na), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DownloadProgressStatus(base, "na", DownloadVariant{}, 120); got.Speed != 0 {
		t.Fatalf("expected speed 0 for N/A, got %v", got.Speed)
	}
}

func TestPlanDownload(t *testing.T) {
	video := func(codec, pixFmt, profile string, level, height int) Stream {
		return Stream{Index: 0, CodecType: "video", CodecName: codec, PixFmt: pixFmt, Profile: profile, Level: level, Height: height}
	}
	audio := func(codec string, channels int) Stream {
		return Stream{Index: 1, CodecType: "audio", CodecName: codec, Channels: channels}
	}
	cases := []struct {
		name      string
		info      *MediaInfo
		variant   DownloadVariant
		copyVideo bool
		copyAudio bool
	}{
		{"h264+aac stereo remuxes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("aac", 2)}}, DownloadVariant{}, true, true},
		{"main profile remuxes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "Main", 40, 720), audio("aac", 2)}}, DownloadVariant{}, true, true},
		{"unknown level tolerated", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 0, 1080), audio("aac", 2)}}, DownloadVariant{}, true, true},
		{"level above 5.1 encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 52, 2160), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"high 10 profile encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p10le", "High 10", 41, 1080), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"10-bit pix_fmt encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p10le", "High", 41, 1080), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"empty profile encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "", 41, 1080), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"hevc encodes", &MediaInfo{Streams: []Stream{video("hevc", "yuv420p", "Main", 41, 1080), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"downscale request encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("aac", 2)}}, DownloadVariant{MaxHeight: 720}, false, true},
		{"maxheight at source remuxes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("aac", 2)}}, DownloadVariant{MaxHeight: 1080}, true, true},
		{"unknown height encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 0), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"hevc remuxes for hevc-capable client", &MediaInfo{Streams: []Stream{video("hevc", "yuv420p", "Main", 120, 1080), audio("aac", 2)}}, DownloadVariant{HEVC: true}, true, true},
		{"hevc main10 remuxes for hevc-capable client", &MediaInfo{Streams: []Stream{video("hevc", "yuv420p10le", "Main 10", 153, 2160), audio("aac", 2)}}, DownloadVariant{HEVC: true}, true, true},
		{"hevc encodes without client support", &MediaInfo{Streams: []Stream{video("hevc", "yuv420p", "Main", 120, 1080), audio("aac", 2)}}, DownloadVariant{}, false, true},
		{"hevc downscale still encodes", &MediaInfo{Streams: []Stream{video("hevc", "yuv420p", "Main", 120, 1080), audio("aac", 2)}}, DownloadVariant{MaxHeight: 720, HEVC: true}, false, true},
		{"hevc exotic profile encodes", &MediaInfo{Streams: []Stream{video("hevc", "yuv422p10le", "Rext", 120, 1080), audio("aac", 2)}}, DownloadVariant{HEVC: true}, false, true},
		{"multichannel aac re-encodes audio", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("aac", 6)}}, DownloadVariant{}, true, false},
		{"ac3 re-encodes audio", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("ac3", 2)}}, DownloadVariant{}, true, false},
		{"no audio stream", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080)}}, DownloadVariant{}, true, false},
		{"nil info encodes", nil, DownloadVariant{}, false, false},
		{"ac3 copies when the variant names it", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("ac3", 2)}}, DownloadVariant{AudioCopy: "ac3"}, true, true},
		{"surround ac3 still encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("ac3", 6)}}, DownloadVariant{AudioCopy: "ac3"}, true, false},
		{"a stale audio token encodes", &MediaInfo{Streams: []Stream{video("h264", "yuv420p", "High", 41, 1080), audio("aac", 2)}}, DownloadVariant{AudioCopy: "ac3"}, true, false},
	}
	for _, tc := range cases {
		got := planDownload(tc.info, tc.variant)
		if got.copyVideo != tc.copyVideo || got.copyAudio != tc.copyAudio {
			t.Errorf("%s: planDownload = {video:%v audio:%v}, want {video:%v audio:%v}",
				tc.name, got.copyVideo, got.copyAudio, tc.copyVideo, tc.copyAudio)
		}
	}

	// The audio decision follows the language-selected stream, German AC3 first and English AAC requested
	multi := &MediaInfo{Streams: []Stream{
		video("h264", "yuv420p", "High", 41, 1080),
		{Index: 1, CodecType: "audio", CodecName: "ac3", Channels: 6, Language: "deu"},
		{Index: 2, CodecType: "audio", CodecName: "aac", Channels: 2, Language: "eng"},
	}}
	if got := planDownload(multi, DownloadVariant{AudioLang: "eng"}); !got.copyAudio {
		t.Error("expected copyAudio for the selected aac track")
	}
	if got := planDownload(multi, DownloadVariant{}); got.copyAudio {
		t.Error("expected audio re-encode for the default ac3 track")
	}
}

func TestDownloadKeyNaming(t *testing.T) {
	// Default-track variant keeps the bare key, so artifacts already on disk stay valid
	if got := downloadKey("abc", DownloadVariant{}); got != "abc-0" {
		t.Errorf(`downloadKey default = %q, want "abc-0"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{MaxHeight: 720}); got != "abc-720" {
		t.Errorf(`downloadKey 720p = %q, want "abc-720"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{MaxHeight: 720, AudioLang: "ger"}); got != "abc-720-ger" {
		t.Errorf(`downloadKey 720p/ger = %q, want "abc-720-ger"`, got)
	}
	// Hostile/odd language tags must not break filenames
	if got := downloadKey("abc", DownloadVariant{AudioLang: "../G ER!"}); got != "abc-0-ger" {
		t.Errorf(`downloadKey sanitized = %q, want "abc-0-ger"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{HEVC: true}); got != "abc-0-hevc" {
		t.Errorf(`downloadKey hevc = %q, want "abc-0-hevc"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{MaxHeight: 0, AudioLang: "ger", HEVC: true}); got != "abc-0-ger-hevc" {
		t.Errorf(`downloadKey ger+hevc = %q, want "abc-0-ger-hevc"`, got)
	}
	// The audio dimension goes last, so every key above keeps its name
	if got := downloadKey("abc", DownloadVariant{AudioCopy: "ac3"}); got != "abc-0-ac3" {
		t.Errorf(`downloadKey ac3 = %q, want "abc-0-ac3"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{MaxHeight: 720, AudioLang: "ger", HEVC: true, AudioCopy: "eac3"}); got != "abc-720-ger-hevc-eac3" {
		t.Errorf(`downloadKey full = %q, want "abc-720-ger-hevc-eac3"`, got)
	}
	if got := downloadKey("abc", DownloadVariant{Remux: true}); got != "abc-0-remux" {
		t.Errorf(`downloadKey remux = %q, want "abc-0-remux"`, got)
	}
}

// Only a render that really differs forks the cache, so an AAC source keeps the key it already has on disk
func TestAudioCopyToken(t *testing.T) {
	withAudio := func(codec string, channels int) *MediaInfo {
		return &MediaInfo{Streams: []Stream{
			{Index: 0, CodecType: "video", CodecName: "h264"},
			{Index: 1, CodecType: "audio", CodecName: codec, Channels: channels},
		}}
	}
	everything := NewClientCapabilities(nil, []string{"aac", "ac3", "eac3", "dts", "truehd", "flac", "mp3", "alac"}, nil)

	cases := []struct {
		name string
		info *MediaInfo
		caps ClientCapabilities
		want string
	}{
		{"aac folds away", withAudio("aac", 2), everything, ""},
		{"ac3 forks", withAudio("ac3", 2), everything, "ac3"},
		{"eac3 forks under its ffprobe name", withAudio("eac3", 2), everything, "eac3"},
		{"surround never forks, it encodes either way", withAudio("ac3", 6), everything, ""},
		{"a client without ac3 does not fork", withAudio("ac3", 2), ClientCapabilities{}, ""},
		{"truehd is never copied into mp4", withAudio("truehd", 2), everything, ""},
		{"dts is never copied into mp4", withAudio("dts", 2), everything, ""},
		{"flac is not an mp4 download codec", withAudio("flac", 2), everything, ""},
		{"no audio at all", &MediaInfo{Streams: []Stream{{Index: 0, CodecType: "video", CodecName: "h264"}}}, everything, ""},
		{"nil info", nil, everything, ""},
	}
	for _, tc := range cases {
		if got := AudioCopyToken(tc.info, "", tc.caps); got != tc.want {
			t.Errorf("%s: AudioCopyToken = %q, want %q", tc.name, got, tc.want)
		}
	}

	// The token follows the language-selected track, not the first one
	multi := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 1, CodecType: "audio", CodecName: "ac3", Channels: 2, Language: "deu"},
		{Index: 2, CodecType: "audio", CodecName: "aac", Channels: 2, Language: "eng"},
	}}
	if got := AudioCopyToken(multi, "eng", everything); got != "" {
		t.Errorf("the selected aac track forked the key as %q", got)
	}
	if got := AudioCopyToken(multi, "", everything); got != "ac3" {
		t.Errorf("the default ac3 track produced %q, want ac3", got)
	}
}

func TestHEVCRemuxEligible(t *testing.T) {
	hevc := &MediaInfo{Streams: []Stream{{Index: 0, CodecType: "video", CodecName: "hevc", PixFmt: "yuv420p", Profile: "Main", Level: 120, Height: 1080}}}
	if !HEVCRemuxEligible(hevc, 0) {
		t.Error("expected hevc main 1080p to be remux-eligible")
	}
	if HEVCRemuxEligible(hevc, 720) {
		t.Error("downscale request must not be remux-eligible")
	}
	h264 := &MediaInfo{Streams: []Stream{{Index: 0, CodecType: "video", CodecName: "h264", PixFmt: "yuv420p", Profile: "High", Level: 41, Height: 1080}}}
	if HEVCRemuxEligible(h264, 0) {
		t.Error("h264 source must fold the hevc flag (artifact identical)")
	}
	if HEVCRemuxEligible(nil, 0) {
		t.Error("nil info must not be eligible")
	}
}

func TestNormalizeLang(t *testing.T) {
	cases := map[string]string{
		"de": "ger", "deu": "ger", "GER": "ger",
		"fr": "fre", "fra": "fre",
		"en": "eng", "eng": "eng",
		"": "", "xx": "xx",
		"cs": "cze", "ces": "cze", "cze": "cze",
		"el": "gre", "ell": "gre",
		"zh": "chi", "zho": "chi",
		"ms": "may", "msa": "may",
		"ro": "rum", "ron": "rum",
		"nl": "dut", "nld": "dut",
		"hr": "hrv", "hrv": "hrv",
		"vi": "vie", "id": "ind", "fil": "fil",
		"pt-BR": "por", "en-US": "eng",
		"und": "", "  ": "",
	}
	for in, want := range cases {
		if got := NormalizeLang(in); got != want {
			t.Errorf("NormalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSelectAudioStream(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video"},
		{Index: 1, CodecType: "audio", Language: "deu"},
		{Index: 2, CodecType: "audio", Language: "eng", Default: true},
		{Index: 3, CodecType: "audio", Language: "eng"},
	}}

	// Language variants must match across 639-1/2 spellings
	if idx, ok := SelectAudioStream(info, "ger"); !ok || idx != 1 {
		t.Errorf(`SelectAudioStream("ger") = %d,%v, want 1,true`, idx, ok)
	}
	if idx, ok := SelectAudioStream(info, "de"); !ok || idx != 1 {
		t.Errorf(`SelectAudioStream("de") = %d,%v, want 1,true`, idx, ok)
	}
	if idx, ok := SelectAudioStream(info, "eng"); !ok || idx != 2 {
		t.Errorf(`SelectAudioStream("eng") = %d,%v, want 2,true`, idx, ok)
	}
	if _, ok := SelectAudioStream(info, "jpn"); ok {
		t.Error(`SelectAudioStream("jpn") should not match`)
	}
	if _, ok := SelectAudioStream(info, ""); ok {
		t.Error(`SelectAudioStream("") should not match`)
	}
	if _, ok := SelectAudioStream(nil, "eng"); ok {
		t.Error("SelectAudioStream(nil) should not match")
	}
}

func TestDefaultAudioLang(t *testing.T) {
	withDefault := &MediaInfo{Streams: []Stream{
		{Index: 1, CodecType: "audio", Language: "deu"},
		{Index: 2, CodecType: "audio", Language: "eng", Default: true},
	}}
	if got := DefaultAudioLang(withDefault); got != "eng" {
		t.Errorf("DefaultAudioLang = %q, want eng", got)
	}
	noDefault := &MediaInfo{Streams: []Stream{
		{Index: 1, CodecType: "audio", Language: "deu"},
		{Index: 2, CodecType: "audio", Language: "eng"},
	}}
	if got := DefaultAudioLang(noDefault); got != "ger" {
		t.Errorf("DefaultAudioLang without default flag = %q, want ger (first stream)", got)
	}
	if got := DefaultAudioLang(&MediaInfo{}); got != "" {
		t.Errorf("DefaultAudioLang no audio = %q, want empty", got)
	}
}

func TestPruneDownloadCacheEvictsOldest(t *testing.T) {
	base := t.TempDir()
	dir := DownloadDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, size int, age time.Duration) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write("old-0.mp4", 1000, 48*time.Hour)
	write("mid-0.mp4", 1000, 24*time.Hour)
	write("new-0.mp4", 1000, time.Hour)

	PruneDownloadCache(base, 2200)

	if _, err := os.Stat(filepath.Join(dir, "old-0.mp4")); !os.IsNotExist(err) {
		t.Fatal("expected oldest artifact to be pruned")
	}
	for _, name := range []string{"mid-0.mp4", "new-0.mp4"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected %s to survive: %v", name, err)
		}
	}

	PruneDownloadCache(base, 0)
	if _, err := os.Stat(filepath.Join(dir, "new-0.mp4")); err != nil {
		t.Fatal("prune with zero budget must be a no-op")
	}
}

// Pruning after a finished render must spare its own file, or the polling client is told to prepare it again
func TestPruneDownloadCacheKeepsARegisteredRendersArtifact(t *testing.T) {
	base := t.TempDir()
	dir := DownloadDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fresh-0.mp4", "old-0.mp4"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	downloads.mu.Lock()
	downloads.running["fresh-0"] = true
	downloads.mu.Unlock()
	defer func() {
		downloads.mu.Lock()
		delete(downloads.running, "fresh-0")
		downloads.mu.Unlock()
	}()

	PruneDownloadCache(base, 100)

	if _, err := os.Stat(filepath.Join(dir, "fresh-0.mp4")); err != nil {
		t.Errorf("the artifact of a registered render was evicted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old-0.mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unclaimed artifact survived the budget: %v", err)
	}
}

// Artifacts too big for the budget would evict the whole cache and still go, so they fail, which stops the client asking again
func TestARenderTooBigForTheCacheFailsInsteadOfLooping(t *testing.T) {
	base := t.TempDir()
	dir := DownloadDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, "huge-0.mp4")
	spec := renderSpec{
		baseDir: base, key: "huge-0", maxCacheBytes: 1000,
		artifactPath: func() string { return artifact },
	}
	if err := os.WriteFile(artifact, make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	err := spec.settleCache()
	if err == nil {
		t.Fatal("an artifact larger than the whole cache was accepted")
	}
	if !strings.Contains(err.Error(), "download cache") {
		t.Errorf("the reason reads %q, want it to name the cache budget", err)
	}
	if _, statErr := os.Stat(artifact); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the oversized artifact was kept: %v", statErr)
	}

	if err := os.WriteFile(artifact, make([]byte, 500), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := spec.settleCache(); err != nil {
		t.Fatalf("an artifact inside the budget was rejected: %v", err)
	}
	if _, statErr := os.Stat(artifact); statErr != nil {
		t.Errorf("an artifact inside the budget was removed: %v", statErr)
	}
}

func TestDownloadBitrateLadder(t *testing.T) {
	cases := map[int]int{2160: 18000, 1080: 6000, 720: 3000, 480: 1500, 360: 800, 240: 800}
	for h, want := range cases {
		if got := downloadBitrateKbps(0, 0, h); got != want {
			t.Errorf("downloadBitrateKbps(%d) = %d, want %d", h, got, want)
		}
	}
}

func TestDownloadBitrateMatchesVariantLadder(t *testing.T) {
	for _, height := range []int{4320, 2160, 1440, 1080, 900, 720, 600, 480, 400, 360, 240, 0} {
		want := variantLadder[len(variantLadder)-1].kbps
		for _, rung := range variantLadder {
			if height >= rung.h {
				want = rung.kbps
				break
			}
		}
		if got := downloadBitrateKbps(0, 0, height); got != want {
			t.Errorf("downloadBitrateKbps(%d) = %d, want %d", height, got, want)
		}
	}
}

func TestDownloadAndStreamAgreeOnEveryRungOfASource(t *testing.T) {
	for _, src := range [][2]int{{1920, 1080}, {1920, 800}, {1916, 796}, {3840, 1744}, {1280, 536}, {2560, 1440}, {720, 405}, {1080, 1920}, {608, 1080}, {1440, 2560}} {
		stream := &Stream{CodecName: "hevc", Width: src[0], Height: src[1], FrameRate: 24}
		for _, v := range buildVariants(stream, 0, 0, 0) {
			if got := downloadBitrateKbps(src[0], src[1], v.Height); got != v.BitrateKbps {
				t.Errorf("%dx%d at %dp downloads at %dk and streams at %dk", src[0], src[1], v.Height, got, v.BitrateKbps)
			}
		}
	}
}

func TestEncoderLabel(t *testing.T) {
	cases := []struct {
		name     string
		plan     downloadPlan
		selected HWAccel
		useHW    bool
		want     string
	}{
		{"a stream copy names no encoder", downloadPlan{copyVideo: true}, HWNVENC, true, "copy"},
		{"nvenc", downloadPlan{}, HWNVENC, true, "h264_nvenc"},
		{"qsv", downloadPlan{}, HWQSV, true, "h264_qsv"},
		{"vaapi", downloadPlan{}, HWVAAPI, true, "h264_vaapi"},
		{"hardware available but not used", downloadPlan{}, HWNVENC, false, "libx264"},
		{"no hardware", downloadPlan{}, HWNone, true, "libx264"},
	}
	for _, c := range cases {
		if got := encoderLabel(c.plan, &Capabilities{Selected: c.selected}, c.useHW); got != c.want {
			t.Errorf("%s: encoderLabel = %q, want %q", c.name, got, c.want)
		}
	}
}

// Killed renders leave a .part and .progress behind, which the sweep collects once old enough to prove nothing writes them
func TestPruneDownloadCacheReclaimsOrphans(t *testing.T) {
	base := t.TempDir()
	dir := DownloadDir(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, age time.Duration) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, 10), 0o644); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write("dead-0.mp4.part", 2*downloadOrphanAge)
	write("dead-0.progress", 2*downloadOrphanAge)
	write("fresh-0.mp4.part", time.Second)
	write("live-0.mp4.part", 2*downloadOrphanAge)
	downloads.mu.Lock()
	downloads.running["live-0"] = true
	downloads.mu.Unlock()
	defer func() {
		downloads.mu.Lock()
		delete(downloads.running, "live-0")
		downloads.mu.Unlock()
	}()

	PruneDownloadCache(base, 0)

	for _, name := range []string{"dead-0.mp4.part", "dead-0.progress"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s survived the orphan sweep", name)
		}
	}
	for _, name := range []string{"fresh-0.mp4.part", "live-0.mp4.part"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was collected while its render was alive: %v", name, err)
		}
	}
}

func TestArtifactKey(t *testing.T) {
	cases := map[string]string{
		"abc-1080.mp4.part":     "abc-1080",
		"abc-1080.progress":     "abc-1080",
		"abc-1080-ger-hevc.mp4": "abc-1080-ger-hevc",
		"abc-a192.m4a.part":     "abc-a192",
		"abc-a192.progress":     "abc-a192",
		"abc-sub-0f.vtt":        "abc-sub-0f",
		"abc-sub-0f.vtt.part":   "abc-sub-0f",
		"nothing-to-strip":      "nothing-to-strip",
	}
	for name, want := range cases {
		if got := artifactKey(name); got != want {
			t.Errorf("artifactKey(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestDownloadReconfigurationKeepsRunningJobsCounted(t *testing.T) {
	defer ConfigureDownloads(DownloadsConfig{MaxConcurrent: 1, AudioMaxConcurrent: 2})
	for _, l := range []*workgroup.Limiter{downloads.videoLimit, downloads.audioLimit} {
		ConfigureDownloads(DownloadsConfig{MaxConcurrent: 2, AudioMaxConcurrent: 2})
		for range 2 {
			if err := l.Acquire(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		ConfigureDownloads(DownloadsConfig{MaxConcurrent: 1, AudioMaxConcurrent: 1})
		for range 2 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			err := l.Acquire(ctx)
			cancel()
			if err == nil {
				l.Release()
				t.Error("reconfigured limit admitted extra work")
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Error(err)
			}
			l.Release()
		}
		if err := l.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		l.Release()
	}
}

func TestDownloadProgressIgnoresIncompleteAndNonFiniteValues(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(DownloadDir(base), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, data     string
		percent, speed float64
	}{
		{"partial timestamp", "out_time_us=60000000\nspeed=2x\nout_time_us=9", 50, 2},
		{"partial speed", "out_time_us=60000000\nspeed=2x\nspeed=19", 50, 2},
		{"infinite speed", "out_time_us=60000000\nspeed=+Infx\n", 50, 0},
		{"not a number", "out_time_us=60000000\nspeed=NaNx\n", 50, 0},
		{"oversized line", "out_time_us=60000000\nspeed=2x\n" + strings.Repeat("x", 32768), 0, 0},
		{"complete tail", strings.Repeat("x", 32768) + "\nout_time_us=60000000\nspeed=2x\n", 50, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(DownloadDir(base), "abc-0.progress"), []byte(tc.data), 0o644); err != nil {
				t.Fatal(err)
			}
			got := DownloadProgressStatus(base, "abc", DownloadVariant{}, 120)
			if got.Percent != tc.percent || got.Speed != tc.speed {
				t.Fatalf("progress = %+v, want %v%% at %vx", got, tc.percent, tc.speed)
			}
		})
	}
}

func BenchmarkDownloadProgressLargeFile(b *testing.B) {
	base := b.TempDir()
	if err := os.MkdirAll(DownloadDir(base), 0o755); err != nil {
		b.Fatal(err)
	}
	file, err := os.Create(filepath.Join(DownloadDir(base), "abc-0.progress"))
	if err != nil {
		b.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("\nout_time_us=60000000\nspeed=2x\n"), 64<<20); err != nil {
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got := DownloadProgressStatus(base, "abc", DownloadVariant{}, 120)
		if got.Percent != 50 || got.Speed != 2 {
			b.Fatalf("progress = %+v", got)
		}
	}
}

// Containers naming the codec by its sample entry still copy, while the other codec never does
func TestCopyableCodecsAcceptEverySpellingOfTheirCodec(t *testing.T) {
	cases := []struct {
		name     string
		stream   Stream
		wantH264 bool
		wantHEVC bool
	}{
		{"h264 high 8-bit", Stream{CodecName: "h264", Profile: "High", PixFmt: "yuv420p", Level: 41}, true, false},
		{"avc1 sample entry", Stream{CodecName: "avc1", Profile: "Main", PixFmt: "yuv420p", Level: 40}, true, false},
		{"10-bit h264 needs an encode", Stream{CodecName: "h264", Profile: "High 10", PixFmt: "yuv420p10le", Level: 41}, false, false},
		{"hevc main 10", Stream{CodecName: "hevc", Profile: "Main 10", PixFmt: "yuv420p10le", Level: 150}, false, true},
		{"hev1 sample entry", Stream{CodecName: "hev1", Profile: "Main", PixFmt: "yuv420p", Level: 120}, false, true},
		{"hvc1 sample entry", Stream{CodecName: "hvc1", Profile: "Main", PixFmt: "yuv420p", Level: 120}, false, true},
		{"av1 copies for neither", Stream{CodecName: "av1", Profile: "Main", PixFmt: "yuv420p"}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CopyableH264(&tc.stream); got != tc.wantH264 {
				t.Errorf("CopyableH264 = %v, want %v", got, tc.wantH264)
			}
			if got := CopyableHEVC(&tc.stream); got != tc.wantHEVC {
				t.Errorf("CopyableHEVC = %v, want %v", got, tc.wantHEVC)
			}
		})
	}
}
