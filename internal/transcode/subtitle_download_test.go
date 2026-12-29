// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the cached WebVTT files of offline downloads

package transcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDownloadSubtitleKeyFollowsTheTrackNotItsPosition(t *testing.T) {
	embedded := SubtitleRendition{StreamIndex: 3}
	sidecar := SubtitleRendition{SourcePath: "/media/film.de.srt"}
	if downloadSubtitleKey("id", embedded) != downloadSubtitleKey("id", SubtitleRendition{StreamIndex: 3, Name: "Renamed", Default: true}) {
		t.Error("labels of a track changed its cache key")
	}
	keys := map[string]bool{}
	for _, sub := range []SubtitleRendition{embedded, {StreamIndex: 4}, sidecar, {SourcePath: "/media/film.en.srt"}} {
		key := downloadSubtitleKey("id", sub)
		if keys[key] {
			t.Errorf("two tracks share the key %s", key)
		}
		keys[key] = true
		if key[:3] != "id-" {
			t.Errorf("key %s does not start with the file id and a dash, so removing the file's artifacts would leave it", key)
		}
	}
}

func TestDownloadSubtitleIsExtractedOnceAndCountsAgainstTheCache(t *testing.T) {
	base := t.TempDir()
	bin := t.TempDir()
	runs := filepath.Join(bin, "runs")
	script := "#!/bin/sh\necho run >> " + runs + "\nfor a; do out=$a; done\nprintf 'WEBVTT\\n\\n00:01.000 --> 00:02.000\\nHi\\n' > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(base, "film.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := SubtitleRendition{StreamIndex: 2}
	for range 2 {
		if err := EnsureDownloadSubtitle(context.Background(), filepath.Join(bin, "ffmpeg"), base, "user", "file", source, sub, 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for DownloadSubtitleInProgress("file", sub) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	path, ready := DownloadSubtitleReady(base, "file", source, sub)
	if !ready {
		t.Fatal("the extracted subtitle is not ready")
	}
	if data, _ := os.ReadFile(runs); string(data) != "run\n" {
		t.Errorf("ffmpeg ran %q, want once since the second request finds the cached file", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := DownloadCacheSize(base); got != info.Size() {
		t.Errorf("download cache size = %d, want the %d bytes of the WebVTT file", got, info.Size())
	}
	RemoveDownloadArtifacts(base, []string{"file"})
	if _, ready := DownloadSubtitleReady(base, "file", source, sub); ready {
		t.Error("removing the file's artifacts left its WebVTT file")
	}
}

func TestFailedDownloadSubtitleBacksOff(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "film.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := SubtitleRendition{StreamIndex: 5}
	if err := EnsureDownloadSubtitle(context.Background(), "/bin/false", base, "user", "broken", source, sub, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for DownloadSubtitleInProgress("broken", sub) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if retry := DownloadSubtitleRetryAfter(base, "broken", sub); retry <= 0 {
		t.Error("a failed extraction left no back-off, so every reconcile would read the whole source again")
	}
	if _, ready := DownloadSubtitleReady(base, "broken", source, sub); ready {
		t.Error("a failed extraction reads as ready")
	}
}
