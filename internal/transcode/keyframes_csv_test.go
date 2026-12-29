// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Keyframe times are the segment grid on the remux path, so a misparsed line moves every boundary after it

package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseKeyframeCSV(t *testing.T) {
	// With csv=p=0 each line is pts_time and flags, and a keyframe is a line whose second field carries K
	out := []byte(`0.000000,K__
2.002000,___
4.004000,K__
side_data
not-a-number,K__
8.008000,K_C
`)
	got, _, err := parseKeyframeCSV(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0, 4.004, 8.008}
	if len(got) != len(want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parsed %v, want %v", got, want)
		}
	}
}

// Containers with edit lists can step a timestamp back, and the grid must stay monotonic or a segment starts before the last ended
func TestParseKeyframeCSVKeepsTimesMonotonic(t *testing.T) {
	out := []byte("10.0,K\n5.0,K\n12.0,K\n")
	got, _, err := parseKeyframeCSV(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(got); i++ {
		if got[i] < got[i-1] {
			t.Fatalf("times went backwards: %v", got)
		}
	}
	if len(got) != 3 || got[1] != 10 {
		t.Fatalf("parsed %v, want the out-of-order time clamped to 10", got)
	}
}

// Truncated lists are not a grid, and the cache must not turn one into a grid for the next session either
func TestProbeKeyframesNeverServesATruncatedList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	media := filepath.Join(dir, "film.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	probes := filepath.Join(dir, "probes")
	ffprobe := filepath.Join(dir, "ffprobe")
	script := fmt.Sprintf("#!/bin/sh\necho probe >> %s\nawk 'BEGIN{for(i=0;i<%d;i++) print i*4\",K\"}'\n", probes, remuxMaxSegments+5)
	if err := os.WriteFile(ffprobe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		times, err := probeKeyframes(context.Background(), ffprobe, media)
		if !errors.Is(err, errTooManyKeyframes) || times != nil {
			t.Fatalf("attempt %d returned %d times and %v, want no grid", attempt, len(times), err)
		}
	}
	data, err := os.ReadFile(probes)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "probe"); got != 1 {
		t.Errorf("the file was probed %d times, want the cached verdict to answer the second call", got)
	}
}

func TestParseKeyframeCSVEmpty(t *testing.T) {
	if got, _, err := parseKeyframeCSV(strings.NewReader("")); err != nil || len(got) != 0 {
		t.Errorf("parseKeyframeCSV(nil) = %v, want nothing", got)
	}
}

func TestKeyframeParserBoundsRetainedFramesInsteadOfTotalOutput(t *testing.T) {
	chunk := strings.Repeat("0.0,___\n", 1024)
	readers := make([]io.Reader, 5002)
	readers[0] = strings.NewReader("0,K\n")
	for i := 1; i < len(readers)-1; i++ {
		readers[i] = strings.NewReader(chunk)
	}
	readers[len(readers)-1] = strings.NewReader("36000,K\n")
	got, truncated, err := parseKeyframeCSV(io.MultiReader(readers...))
	if err != nil || truncated || len(got) != 2 || got[1] != 36000 {
		t.Fatalf("long packet stream: %v, %v", got, err)
	}
	var dense strings.Builder
	for i := range remuxMaxSegments + 5 {
		fmt.Fprintf(&dense, "%d,K\n", i*4)
	}
	got, truncated, err = parseKeyframeCSV(strings.NewReader(dense.String()))
	if err != nil || len(got) != remuxMaxSegments {
		t.Fatalf("keyframe list past the cap: %d entries, %v", len(got), err)
	}
	if !truncated {
		t.Fatal("a list past the cap was not reported as truncated")
	}
	if _, _, err := parseKeyframeCSV(strings.NewReader(strings.Repeat("x", 1<<20))); err == nil {
		t.Fatal("unbounded packet line accepted")
	}
}
