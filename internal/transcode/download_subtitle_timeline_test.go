// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Proves that offline WebVTT cues land on the timeline of the downloaded MP4 when the source does not start at zero

package transcode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDownloadSubtitlesFollowTheRenderTimeline(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG for real subtitle timeline tests")
	}
	ffprobe := os.Getenv("MATINEE_TEST_FFPROBE")
	if ffprobe == "" {
		ffprobe = filepath.Join(filepath.Dir(ffmpeg), "ffprobe")
	}
	dir := t.TempDir()
	cues := filepath.Join(dir, "cues.srt")
	if err := os.WriteFile(cues, []byte("1\n00:00:02,000 --> 00:00:03,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "source.mkv")
	runBurnCommand(t, ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=black:s=320x240:r=25:d=6",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-i", cues,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "srt",
		"-output_ts_offset", "30", source)
	if err := os.WriteFile(filepath.Join(dir, "source.en.srt"), []byte("1\n00:00:02,000 --> 00:00:03,000\nSidecar\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	info, err := Probe(ctx, ffprobe, source)
	if err != nil {
		t.Fatal(err)
	}
	if start := firstVideoPTS(t, ffprobe, source); start < 29 {
		t.Fatalf("fixture starts at %.3fs, the test needs a source that does not start at zero", start)
	}
	subs := BuildSubtitleRenditions(info, source)
	if len(subs) != 2 {
		t.Fatalf("want the embedded and the sidecar subtitle, got %d", len(subs))
	}

	cases := []struct {
		name    string
		variant DownloadVariant
	}{
		{"copied video keeps the cues in place", DownloadVariant{}},
		{"encoded video keeps the cues in place", DownloadVariant{MaxHeight: 144}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			if err := generateDownloadMP4(ctx, nil, ffmpeg, base, "file", source, c.variant, info); err != nil {
				t.Fatal(err)
			}
			render := downloadMP4Path(base, "file", c.variant)
			renderStart := firstVideoPTS(t, ffprobe, render)
			for _, sub := range subs {
				key := downloadSubtitleKey("file", sub)
				if err := generateDownloadSubtitle(ctx, ffmpeg, base, key, source, sub); err != nil {
					t.Fatal(err)
				}
				vtt, err := os.ReadFile(downloadSubtitlePath(base, "file", sub))
				if err != nil {
					t.Fatal(err)
				}
				cue := firstCueStart(t, string(vtt))
				if got := cue - renderStart; got < 1.9 || got > 2.1 {
					t.Fatalf("%s cue sits %.3fs after the first frame of the download, want 2s", sub.Name, got)
				}
			}
		})
	}
}

func firstVideoPTS(t *testing.T, ffprobe, path string) float64 {
	t.Helper()
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-read_intervals", "%+#1",
		"-show_entries", "frame=pts_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	value, err := strconv.ParseFloat(strings.TrimSpace(strings.Split(first, ",")[0]), 64)
	if err != nil {
		t.Fatalf("ffprobe %s gave no frame time: %q", path, out)
	}
	return value
}

func firstCueStart(t *testing.T, vtt string) float64 {
	t.Helper()
	for line := range strings.SplitSeq(vtt, "\n") {
		if !strings.Contains(line, "-->") {
			continue
		}
		stamp := strings.TrimSpace(strings.Split(line, "-->")[0])
		parts := strings.Split(stamp, ":")
		var seconds float64
		for _, part := range parts {
			value, err := strconv.ParseFloat(part, 64)
			if err != nil {
				t.Fatalf("cue time %q: %v", stamp, err)
			}
			seconds = seconds*60 + value
		}
		return seconds
	}
	t.Fatalf("no cue in %q", vtt)
	return 0
}
