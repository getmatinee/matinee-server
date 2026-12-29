// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the fingerprint matcher and season aggregation on synthetic arrays, with no ffmpeg involved

package introdetect

import (
	"context"
	"encoding/binary"
	"math/rand"
	"testing"
)

func noiseArray(r *rand.Rand, n int) []uint32 {
	out := make([]uint32, n)
	for i := range out {
		out[i] = r.Uint32()
	}
	return out
}

// Flips up to maxFlips random bits per point to simulate encoder differences
func embed(r *rand.Rand, arr, theme []uint32, offset, maxFlips int) {
	for i, v := range theme {
		flipped := v
		for f := 0; f < r.Intn(maxFlips+1); f++ {
			flipped ^= 1 << uint(r.Intn(32))
		}
		arr[offset+i] = flipped
	}
}

func TestMatchPairFindsSharedRun(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	theme := noiseArray(r, 400)
	a := noiseArray(r, 2000)
	b := noiseArray(r, 2000)
	embed(r, a, theme, 50, 2)
	embed(r, b, theme, 130, 2)

	run, ok := matchPair(a, b, 6, 4, 10, 120)
	if !ok {
		t.Fatal("matchPair found nothing")
	}
	if run.startA < 47 || run.startA > 53 || run.endA < 447 || run.endA > 453 {
		t.Errorf("run A = [%d,%d), want ~[50,450)", run.startA, run.endA)
	}
	if run.startB < 127 || run.startB > 133 {
		t.Errorf("run B start = %d, want ~130", run.startB)
	}
	if shift := run.startA - run.startB; shift != -80 {
		t.Errorf("shift = %d, want -80", shift)
	}
}

func TestMatchPairGapTolerance(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	theme := noiseArray(r, 300)
	a := noiseArray(r, 1000)
	b := noiseArray(r, 1000)
	embed(r, a, theme, 100, 0)
	embed(r, b, theme, 100, 0)
	// Three corrupt interior points stay within maxGap=4, so the run holds
	for i := 240; i < 243; i++ {
		b[i] ^= 0xFFFF0000
	}
	run, ok := matchPair(a, b, 6, 4, 10, 100)
	if !ok || run.endA-run.startA < 290 {
		t.Errorf("3-point gap should not split the run, got ok=%v len=%d", ok, run.endA-run.startA)
	}

	// Six corrupt points exceed maxGap, so the run splits and the longer half wins
	for i := 240; i < 246; i++ {
		b[i] ^= 0x0000FFFF
	}
	run, ok = matchPair(a, b, 6, 4, 10, 100)
	if !ok {
		t.Fatal("split run should still return the longer half")
	}
	if length := run.endA - run.startA; length >= 290 || length < 100 {
		t.Errorf("expected the longer half after a split, got len=%d", length)
	}
}

func TestMatchPairNegatives(t *testing.T) {
	r := rand.New(rand.NewSource(9))
	if _, ok := matchPair(noiseArray(r, 2000), noiseArray(r, 2000), 6, 4, 10, 120); ok {
		t.Error("pure noise must not match")
	}

	theme := noiseArray(r, 80)
	a := noiseArray(r, 1000)
	b := noiseArray(r, 1000)
	embed(r, a, theme, 10, 0)
	embed(r, b, theme, 400, 0)
	if _, ok := matchPair(a, b, 6, 4, 10, 120); ok {
		t.Error("run below minPoints must not match")
	}
}

func TestFingerprintPassAggregation(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	// 500 points is ~62s at secondsPerPoint
	theme := noiseArray(r, 500)
	eps := make([]Episode, 4)
	fps := make([][]uint32, 4)
	// Episode 3 carries no theme
	offsets := []int{40, 120, 80, -1}
	for i := range eps {
		eps[i] = Episode{Duration: 1500}
		fps[i] = noiseArray(r, 4000)
		if offsets[i] >= 0 {
			embed(r, fps[i], theme, offsets[i], 2)
		}
	}

	cfg := DefaultConfig()
	minPoints := int(cfg.MinIntroSec / secondsPerPoint)
	candidates := map[int][]segmentCandidate{}
	for a := range 4 {
		for b := a + 1; b < 4; b++ {
			run, ok := matchPair(fps[a], fps[b], cfg.HammingMax, cfg.MaxGapPoints, cfg.MinShiftVotes, minPoints)
			if !ok {
				continue
			}
			candidates[a] = append(candidates[a], segmentCandidate{float64(run.startA) * secondsPerPoint, float64(run.endA) * secondsPerPoint})
			candidates[b] = append(candidates[b], segmentCandidate{float64(run.startB) * secondsPerPoint, float64(run.endB) * secondsPerPoint})
		}
	}
	if len(candidates[3]) != 0 {
		t.Errorf("theme-less episode collected %d candidates", len(candidates[3]))
	}
	for i := range 3 {
		if len(candidates[i]) != 2 {
			t.Errorf("episode %d expected 2 candidates, got %d", i, len(candidates[i]))
			continue
		}
		start := medianOf(candidates[i], func(c segmentCandidate) float64 { return c.start })
		want := float64(offsets[i]) * secondsPerPoint
		if start < want-1 || start > want+1 {
			t.Errorf("episode %d start = %.2f, want ~%.2f", i, start, want)
		}
	}
}

func TestDropLengthOutliers(t *testing.T) {
	cands := []segmentCandidate{
		{start: 10, end: 70},
		{start: 12, end: 71},
		{start: 11, end: 72},
		{start: 10, end: 200},
	}
	kept := dropLengthOutliers(cands, 16*secondsPerPoint)
	if len(kept) != 3 {
		t.Errorf("expected the 190s outlier dropped, kept %d", len(kept))
	}
}

func TestParseRawFingerprint(t *testing.T) {
	buf := make([]byte, 9)
	binary.LittleEndian.PutUint32(buf[0:], 0xDEADBEEF)
	binary.LittleEndian.PutUint32(buf[4:], 0x12345678)
	// The 9th byte is a truncated tail that must be ignored
	buf[8] = 0xFF
	fp := parseRawFingerprint(buf)
	if len(fp) != 2 || fp[0] != 0xDEADBEEF || fp[1] != 0x12345678 {
		t.Errorf("parse = %#v", fp)
	}
}

func TestMatchSnippetLocatesIntro(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	cfg := DefaultConfig()
	theme := noiseArray(r, 400)

	window := noiseArray(r, 4000)
	embed(r, window, theme, 300, 2)

	snippet := make([]uint32, len(theme))
	copy(snippet, theme)
	embed(r, snippet, theme, 0, 1)

	minPoints := int(cfg.MinIntroSec / secondsPerPoint)
	seg, ok := matchSnippet(window, snippet, cfg, 3, minPoints)
	if !ok {
		t.Fatal("matchSnippet found nothing")
	}
	wantStart := 300 * secondsPerPoint
	if seg.Start < wantStart-2 || seg.Start > wantStart+2 {
		t.Errorf("segment start = %.1fs, want ~%.1fs", seg.Start, wantStart)
	}
	if seg.Source != "fingerprint" {
		t.Errorf("source = %q", seg.Source)
	}
}

func TestMatchSnippetRejectsAbsentTheme(t *testing.T) {
	r := rand.New(rand.NewSource(9))
	cfg := DefaultConfig()
	window := noiseArray(r, 4000)
	snippet := noiseArray(r, 400)

	minPoints := int(cfg.MinIntroSec / secondsPerPoint)
	if _, ok := matchSnippet(window, snippet, cfg, 3, minPoints); ok {
		t.Error("matchSnippet matched pure noise")
	}
}

func TestPairCandidatesStopOnExpiredContext(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	theme := noiseArray(r, 400)
	fps := map[int][]uint32{}
	for i := range 3 {
		arr := noiseArray(r, 2000)
		embed(r, arr, theme, 100+i*10, 1)
		fps[i] = arr
	}
	cfg := DefaultConfig()
	idxs := []int{0, 1, 2}

	live, ok := pairCandidates(context.Background(), cfg, idxs, fps, 100)
	if !ok || len(live) != 3 {
		t.Fatalf("live context gave ok=%v with %d episodes matched, want all 3", ok, len(live))
	}

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	got, ok := pairCandidates(expired, cfg, idxs, fps, 100)
	if ok || len(got) != 0 {
		t.Fatalf("expired context gave ok=%v with %d episodes matched, want none", ok, len(got))
	}
}
