// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for silencedetect output parsing and the intro fallback heuristic

package introdetect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

const sampleStderr = `Input #0, matroska,webm, from 'ep.mkv':
[silencedetect @ 0x55d] silence_start: 87.334
[silencedetect @ 0x55d] silence_end: 89.91 | silence_duration: 2.576
frame= 1 fps=0.0 q=-0.0 size=N/A
[silencedetect @ 0x55d] silence_start: 245.1
[silencedetect @ 0x55d] silence_end: 247.0 | silence_duration: 1.9
`

func TestParseSilence(t *testing.T) {
	gaps := parseSilence(sampleStderr)
	if len(gaps) != 2 {
		t.Fatalf("parsed %d gaps, want 2", len(gaps))
	}
	if gaps[0].start != 87.334 || gaps[0].end != 89.91 {
		t.Errorf("gap 0 = %+v", gaps[0])
	}
}

func TestSilenceIntroFromGaps(t *testing.T) {
	cfg := DefaultConfig()

	seg := silenceIntroFromGaps([]silenceGap{{start: 85, end: 88}}, cfg)
	if seg == nil || seg.Start != 0 || seg.End != 85 || seg.Source != "silence" {
		t.Errorf("qualifying gap: seg = %+v", seg)
	}

	if seg := silenceIntroFromGaps([]silenceGap{{start: 8, end: 12}}, cfg); seg != nil {
		t.Errorf("too-early gap should be rejected, got %+v", seg)
	}
	if seg := silenceIntroFromGaps([]silenceGap{{start: 200, end: 202}}, cfg); seg != nil {
		t.Errorf("gap past MaxIntroSec should be rejected, got %+v", seg)
	}
	if seg := silenceIntroFromGaps(nil, cfg); seg != nil {
		t.Errorf("no gaps should return nil, got %+v", seg)
	}
}

func TestSilenceIntroRejectsOversizedAnalysis(t *testing.T) {
	script := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nhead -c 2097152 /dev/zero >&2\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	segment, err := silenceIntro(ctx, Config{FFmpegBin: script}, "episode.mkv")
	if !errors.Is(err, ffmpegrun.ErrOutputLimit) || segment != nil || ctx.Err() != nil {
		t.Fatalf("oversized analysis = %+v, %v, context=%v", segment, err, ctx.Err())
	}
}
