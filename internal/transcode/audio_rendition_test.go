// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Rendition keys are a wire contract, and changing their shape orphans every artifact already on disk

package transcode

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAudioRenditionKeyStability(t *testing.T) {
	cases := map[int]string{
		128: "abc-a128",
		192: "abc-a192",
		320: "abc-a320",
	}
	for kbps, want := range cases {
		if got := audioRenditionKey("abc", kbps); got != want {
			t.Errorf("audioRenditionKey(abc, %d) = %q, want %q", kbps, got, want)
		}
	}
}

// Video keys are "{fileID}-{height}", which could otherwise read as a bitrate
func TestAudioRenditionKeyDoesNotCollideWithVideo(t *testing.T) {
	video := downloadKey("abc", DownloadVariant{MaxHeight: 128})
	if audio := audioRenditionKey("abc", 128); audio == video {
		t.Fatalf("the audio and video keys are both %q", audio)
	}
}

func TestAudioRenditionLayoutAndReady(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "song.flac")
	if err := os.WriteFile(source, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := audioRenditionPath(base, "abc", 192)
	if want := filepath.Join(DownloadDir(base), "abc-a192.m4a"); path != want {
		t.Fatalf("audioRenditionPath = %q, want %q", path, want)
	}

	if _, _, ok := AudioRenditionReady(base, "abc", source, 192); ok {
		t.Error("a rendition that was never rendered reported ready")
	}
	if err := os.MkdirAll(DownloadDir(base), 0o755); err != nil {
		t.Fatal(err)
	}
	// An empty file is a failed or half-written render, not a result
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := AudioRenditionReady(base, "abc", source, 192); ok {
		t.Error("an empty artifact reported ready")
	}
	if err := os.WriteFile(path+".part", make([]byte, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp, err := renderSource(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishRender(path, source, stamp); err != nil {
		t.Fatal(err)
	}
	got, size, ok := AudioRenditionReady(base, "abc", source, 192)
	if !ok || size != 64 || got != path {
		t.Errorf("AudioRenditionReady = %q,%d,%v", got, size, ok)
	}
	if err := os.WriteFile(source, []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ready := AudioRenditionReady(base, "abc", source, 192); ready {
		t.Fatal("stale audio served after replacing source")
	}
	if err := publishRender(path, source, stamp); err == nil {
		t.Fatal("published a render after a source change")
	}
}

func TestAllowedAudioKbps(t *testing.T) {
	for _, kbps := range []int{128, 192, 320} {
		if !AllowedAudioKbps[kbps] {
			t.Errorf("%d kbps must stay an offered rendition", kbps)
		}
	}
	// An unbounded set would let a client fill the cache with one file
	for _, kbps := range []int{0, 96, 256, 321} {
		if AllowedAudioKbps[kbps] {
			t.Errorf("%d kbps is not an offered rendition", kbps)
		}
	}
}

func TestFFmpegReplacesCachedAudioAfterSourceChange(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("MATINEE_TEST_FFMPEG"), os.Getenv("MATINEE_TEST_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("set MATINEE_TEST_FFMPEG and MATINEE_TEST_FFPROBE for real audio renders")
	}
	keepRenderGateOpen(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "song.flac")
	for _, seconds := range []int{3, 9} {
		runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds), source)
		if _, _, ok := AudioRenditionReady(dir, "track", source, 128); ok {
			t.Fatalf("old audio served after replacing source with %ds", seconds)
		}
		if err := EnsureAudioRendition(t.Context(), ffmpeg, dir, "user", "track", source, 128, 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for AudioRenditionInProgress("track", 128) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		path, _, ok := AudioRenditionReady(dir, "track", source, 128)
		if !ok {
			t.Fatal("missing finished audio")
		}
		got, err := Probe(t.Context(), ffprobe, path)
		if err != nil {
			t.Fatal(err)
		}
		if got.Duration < float64(seconds)-0.1 || got.Duration > float64(seconds)+0.1 {
			t.Fatalf("audio duration %.2f, want %d", got.Duration, seconds)
		}
	}
}
