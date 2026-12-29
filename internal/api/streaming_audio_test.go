// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the audio-quality transcode decision

package api

import (
	"strings"
	"testing"
)

func TestShouldTranscodeAudio(t *testing.T) {
	cases := []struct {
		name          string
		sourceBitrate int
		targetKbps    int
		ext           string
		want          bool
	}{
		{"flac always transcodes", 900000, 320, ".flac", true},
		{"flac with unknown bitrate", 0, 128, ".FLAC", true},
		{"wav always transcodes", 1411000, 192, ".wav", true},
		{"320 mp3 to 128", 320000, 128, ".mp3", true},
		{"128 mp3 to 320 never upscales", 128000, 320, ".mp3", false},
		{"192 mp3 to 192 stays original", 192000, 192, ".mp3", false},
		{"unknown lossy bitrate stays original", 0, 128, ".mp3", false},
		{"no target", 320000, 0, ".mp3", false},
	}
	for _, c := range cases {
		if got := shouldTranscodeAudio(c.sourceBitrate, c.targetKbps, c.ext); got != c.want {
			t.Errorf("%s: shouldTranscodeAudio(%d, %d, %q) = %v, want %v", c.name, c.sourceBitrate, c.targetKbps, c.ext, got, c.want)
		}
	}
}

// Browsers refuse an audiobook served as video, so every indexed audio container needs an audio type
func TestContentTypeForAudioContainers(t *testing.T) {
	cases := map[string]string{
		"/books/novel.m4b": "audio/mp4",
		"/music/song.M4A":  "audio/mp4",
		"/music/song.aac":  "audio/mp4",
		"/music/song.flac": "audio/flac",
		"/films/movie.mp4": "video/mp4",
		"/films/movie.mkv": "video/x-matroska",
	}
	for path, want := range cases {
		if got := contentTypeForPath(path); got != want {
			t.Errorf("contentTypeForPath(%q) = %q, want %q", path, got, want)
		}
	}
	for _, ext := range []string{".mp3", ".flac", ".aac", ".wav", ".m4a", ".m4b", ".ogg", ".opus"} {
		if got := contentTypeForPath("/music/track" + ext); !strings.HasPrefix(got, "audio/") {
			t.Errorf("indexed audio extension %s is served as %s", ext, got)
		}
	}
}
