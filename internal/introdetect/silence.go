// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Low-confidence silence fallback for intros, which only places a skip button the user can ignore

package introdetect

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

type silenceGap struct {
	start, end float64
}

var silenceStartRe = regexp.MustCompile(`silence_start:\s*([0-9.]+)`)
var silenceEndRe = regexp.MustCompile(`silence_end:\s*([0-9.]+)`)

func parseSilence(stderr string) []silenceGap {
	var gaps []silenceGap
	var pendingStart *float64
	for line := range strings.SplitSeq(stderr, "\n") {
		if m := silenceStartRe.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				pendingStart = &v
			}
			continue
		}
		if m := silenceEndRe.FindStringSubmatch(line); m != nil && pendingStart != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > *pendingStart {
				gaps = append(gaps, silenceGap{start: *pendingStart, end: v})
			}
			pendingStart = nil
		}
	}
	return gaps
}

// Takes the first clear silence that starts between MinIntroSec and MaxIntroSec and ends within four minutes
func silenceIntro(ctx context.Context, cfg Config, path string) (*Segment, error) {
	stderr, err := ffmpegrun.StderrOutput(ctx, cfg.FFmpegBin, []string{
		"-hide_banner", "-nostdin", "-t", "300", "-i", path,
		"-map", "0:a:0", "-af", "silencedetect=noise=-50dB:d=1.5", "-f", "null", "-",
	}, ffmpegrun.Analysis)
	if err != nil {
		return nil, err
	}
	return silenceIntroFromGaps(parseSilence(string(stderr)), cfg), nil
}

func silenceIntroFromGaps(gaps []silenceGap, cfg Config) *Segment {
	for _, gap := range gaps {
		if gap.end-gap.start < 1.5 {
			continue
		}
		if gap.start >= cfg.MinIntroSec && gap.end <= 240 && gap.start <= cfg.MaxIntroSec {
			return &Segment{Start: 0, End: gap.start, Source: "silence"}
		}
	}
	return nil
}
