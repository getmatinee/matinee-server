// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the continuous audio-rendition HLS writer arguments

package transcode

import (
	"strings"
	"testing"
)

func TestAudioHLSWriterArgs(t *testing.T) {
	a := AudioRendition{StreamIndex: 2, BitrateKbps: 192, Channels: 6}
	args := audioHLSWriterArgs("/media/in.mkv", "/cache/a0", a, 4, 385, 2)
	joined := strings.Join(args, " ")

	// The seek sits one AAC priming frame past the segment start, so the first packet lands on it
	for _, want := range []string{
		"-copyts -ss 1540.021333 -i /media/in.mkv",
		"-map 0:2 -vn",
		"-c:a aac -ac 6 -ar 48000 -b:a 192k",
		"-f hls",
		"-hls_time 4.000",
		"-start_number 385",
		"-hls_segment_filename /cache/a0/seg-%d.ts",
		"-avoid_negative_ts disabled", "-hls_segment_options avoid_negative_ts=disabled",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args missing %q in: %s", want, joined)
		}
	}
	if strings.Contains(joined, "-nostdin") {
		t.Fatalf("writer args must keep stdin open for the throttle: %s", joined)
	}
	if strings.Contains(joined, "-force_key_frames") || strings.Contains(joined, "-g ") {
		t.Fatalf("audio writer must not carry video GOP flags: %s", joined)
	}
}
