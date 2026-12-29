// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Cue-window arithmetic, where an off-by-one silently drops the first line of a scene

package stream

import (
	"strings"
	"testing"
)

const sample = `WEBVTT

1
00:00:01.000 --> 00:00:04.000
First line

2
00:00:09.500 --> 00:00:12.500 line:90%
Straddles the boundary

3
00:01:30.000 --> 00:01:33.000
Much later
`

func TestSliceWebVTTKeepsOnlyTheWindow(t *testing.T) {
	first := SliceWebVTT(sample, 0, 10)
	if !strings.Contains(first, "First line") {
		t.Error("the first cue is missing from the window it starts in")
	}
	if strings.Contains(first, "Much later") {
		t.Error("a cue from a later window leaked in")
	}
	// ExoPlayer refuses HLS WebVTT segments without the timestamp map, so the header is part of the contract
	if !strings.HasPrefix(first, "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000\n") {
		t.Errorf("every segment needs the timestamp map, got %q", first)
	}
}

// Cues crossing a segment boundary belong to both, or they flicker away at the seam
func TestSliceWebVTTRepeatsACueThatStraddles(t *testing.T) {
	first := SliceWebVTT(sample, 0, 10)
	second := SliceWebVTT(sample, 10, 20)
	if !strings.Contains(first, "Straddles the boundary") {
		t.Error("the straddling cue is missing from the window it starts in")
	}
	if !strings.Contains(second, "Straddles the boundary") {
		t.Error("the straddling cue is missing from the window it ends in")
	}
	if !strings.Contains(second, "line:90%") {
		t.Error("the cue settings were dropped")
	}
}

func TestSliceWebVTTBoundariesAreHalfOpen(t *testing.T) {
	source := "WEBVTT\n\n00:00:05.000 --> 00:00:10.000\nEdge\n"
	if strings.Contains(SliceWebVTT(source, 10, 20), "Edge") {
		t.Error("a cue ending at the window start must not be included")
	}
	if strings.Contains(SliceWebVTT(source, 0, 5), "Edge") {
		t.Error("a cue starting at the window end must not be included")
	}
	if !strings.Contains(SliceWebVTT(source, 4, 6), "Edge") {
		t.Error("a cue overlapping the window must be included")
	}
}

func TestSliceWebVTTAcceptsBothTimestampSpellings(t *testing.T) {
	short := "WEBVTT\n\n01:02.500 --> 01:05.000\nShort form\n"
	if !strings.Contains(SliceWebVTT(short, 60, 70), "Short form") {
		t.Error("mm:ss.mmm timings were not understood")
	}
	long := "WEBVTT\n\n01:00:01.000 --> 01:00:04.000\nLong form\n"
	if !strings.Contains(SliceWebVTT(long, 3600, 3610), "Long form") {
		t.Error("hh:mm:ss.mmm timings were not understood")
	}
}

// An empty track still needs a valid document, or the player reads the response as broken
func TestSliceWebVTTAlwaysReturnsADocument(t *testing.T) {
	for _, source := range []string{"WEBVTT\n\n", ""} {
		if got := SliceWebVTT(source, 0, 10); !strings.Contains(got, "X-TIMESTAMP-MAP") {
			t.Errorf("got %q, want a full segment header", got)
		}
	}
}

func TestSegmentWindow(t *testing.T) {
	durations := []float64{4, 4, 2.5}
	cases := []struct {
		index int
		start float64
		end   float64
	}{
		{0, 0, 4},
		{1, 4, 8},
		{2, 8, 10.5},
	}
	for _, c := range cases {
		start, end, err := SegmentWindow(durations, c.index)
		if err != nil || start != c.start || end != c.end {
			t.Errorf("SegmentWindow(%d) = %v, %v, %v, want %v, %v", c.index, start, end, err, c.start, c.end)
		}
	}
	if _, _, err := SegmentWindow(durations, 3); err == nil {
		t.Error("a segment past the end must be refused rather than served empty")
	}
}

func TestShiftWebVTTMovesEveryCue(t *testing.T) {
	cases := []struct {
		name   string
		offset float64
		want   []string
		gone   []string
	}{
		{"a later offset moves cues and keeps their settings", 2.25,
			[]string{"00:00:03.250 --> 00:00:06.250\nFirst line", "00:00:11.750 --> 00:00:14.750 line:90%", "00:01:32.250 --> 00:01:35.250"}, nil},
		{"an earlier offset clamps a cue crossing zero to zero", -2,
			[]string{"00:00:00.000 --> 00:00:02.000\nFirst line", "00:00:07.500 --> 00:00:10.500 line:90%"}, nil},
		{"a cue pushed wholly before zero is dropped", -5, []string{"00:00:04.500 --> 00:00:07.500"}, []string{"First line"}},
		{"a shift past an hour writes the hour", 3600, []string{"01:00:01.000 --> 01:00:04.000"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ShiftWebVTT(sample, tc.offset)
			if !strings.HasPrefix(got, "WEBVTT\n") {
				t.Errorf("the shifted track lost its header: %q", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in\n%s", want, got)
				}
			}
			for _, gone := range tc.gone {
				if strings.Contains(got, gone) {
					t.Errorf("%q should be gone from\n%s", gone, got)
				}
			}
		})
	}
	if ShiftWebVTT(sample, 0) != sample {
		t.Error("a zero offset changed the track")
	}
}

// The segment handler shifts the whole track before it cuts the window, so a cue moved into a segment shows in it
func TestShiftedCueLandsInTheSegmentItMovedInto(t *testing.T) {
	segment := SliceWebVTT(ShiftWebVTT(sample, 9), 10, 20)
	if !strings.Contains(segment, "First line") {
		t.Errorf("the cue moved to 10 seconds is missing from the segment starting there:\n%s", segment)
	}
}
