// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Embedded cover art is copied without re-encoding, so its file name has to match the codec it came from

package scanner

import "testing"

func TestExtractedCoverIsNamedForItsCodec(t *testing.T) {
	cases := []struct {
		name  string
		codec string
		want  string
	}{
		{"a PNG attached picture stays a PNG", "png", ".png"},
		{"ffprobe reporting it in capitals is the same codec", "PNG", ".png"},
		{"the common JPEG case", "mjpeg", ".jpg"},
		{"an unprobed codec falls back to JPEG", "", ".jpg"},
		{"anything else ffmpeg can copy is treated as JPEG", "bmp", ".jpg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := attachedPicExtension(tc.codec); got != tc.want {
				t.Errorf("attachedPicExtension(%q) = %q, want %q", tc.codec, got, tc.want)
			}
		})
	}
}
