// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the remux keyframe grid validation and probed H.264 codec tags

package transcode

import "testing"

func uniformTimes(n int, gap float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = float64(i) * gap
	}
	return out
}

func TestRemuxGrid(t *testing.T) {
	if _, ok := remuxGrid(uniformTimes(100, 4), 400); !ok {
		t.Fatal("regular 4s GOP source should be remuxable")
	}
	if _, ok := remuxGrid([]float64{0}, 100); ok {
		t.Fatal("single keyframe must not be remuxable")
	}
	if _, ok := remuxGrid([]float64{0, 30, 60}, 90); ok {
		t.Fatal("30s GOPs must not be remuxable")
	}
	if _, ok := remuxGrid(uniformTimes(1000, 0.04), 40); ok {
		t.Fatal("all-intra source must not be remuxable")
	}
	if _, ok := remuxGrid(uniformTimes(10, 4), 400); ok {
		t.Fatal("a tail far beyond the last keyframe must not be remuxable")
	}
}

func TestH264ProbedCodecTag(t *testing.T) {
	cases := []struct {
		profile string
		level   int
		want    string
	}{
		{"High", 40, "avc1.640028"},
		{"High", 51, "avc1.640033"},
		{"Main", 41, "avc1.4d4029"},
		{"Constrained Baseline", 31, "avc1.42c01f"},
	}
	for _, c := range cases {
		v := &Stream{CodecName: "h264", Profile: c.profile, Level: c.level, Width: 1920, Height: 1080}
		if got := h264ProbedCodecTag(v); got != c.want {
			t.Fatalf("h264ProbedCodecTag(%q, %d) = %q, want %q", c.profile, c.level, got, c.want)
		}
	}
	fallback := &Stream{CodecName: "h264", Profile: "High", Width: 1920, Height: 1080}
	if got := h264ProbedCodecTag(fallback); got != "avc1.640028" {
		t.Fatalf("level-0 fallback = %q, want avc1.640028", got)
	}
}
