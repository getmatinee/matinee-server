// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Subtitle playability checked against what the server can actually serve

package api

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/transcode"
)

// Pickers and the HLS manifest must share one predicate, or a viewer is offered a language that produces nothing
func TestSubtitlePlayabilityMatchesWhatCanBeServed(t *testing.T) {
	text := []string{"subrip", "srt", "ass", "ssa", "mov_text", "webvtt", "text", "eia_608", "subviewer"}
	image := []string{"hdmv_pgs_subtitle", "pgssub", "dvd_subtitle", "dvbsub", "dvb_subtitle", "xsub"}

	for _, codec := range text {
		if !transcode.IsTextSubtitle(codec) {
			t.Errorf("%q is served as WebVTT but reported as unplayable", codec)
		}
	}
	for _, codec := range image {
		if transcode.IsTextSubtitle(codec) {
			t.Errorf("%q carries pictures and cannot be served, but is reported as playable", codec)
		}
	}
}
