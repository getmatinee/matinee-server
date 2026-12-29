// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package introdetect finds skippable intro and outro segments offline from chapters, chromaprint correlation and silence
package introdetect

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

// Seconds from the start of the file
type Segment struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Source string  `json:"-"`
}

type Episode struct {
	MediaFileID uuid.UUID
	Path        string
	Duration    float64
}

// Completion distinguishes absent segments from unfinished per-file analysis
type Result struct {
	Complete    bool
	Failure     string
	Skipped     string
	MediaFileID uuid.UUID
	Recap       *Segment
	Intro       *Segment
	Outro       *Segment
}

type Config struct {
	FFmpegBin      string
	FFprobeBin     string
	IntroWindowSec float64
	OutroWindowSec float64
	MinIntroSec    float64
	MaxIntroSec    float64
	MinOutroSec    float64
	MaxOutroSec    float64
	HammingMax     int
	MaxGapPoints   int
	MinShiftVotes  int
	Logf           func(format string, args ...any)
}

func DefaultConfig() Config {
	return Config{
		FFmpegBin:      transcode.FFmpegBin,
		FFprobeBin:     transcode.FFprobeBin,
		IntroWindowSec: 900,
		OutroWindowSec: 300,
		MinIntroSec:    15,
		MaxIntroSec:    150,
		MinOutroSec:    20,
		MaxOutroSec:    240,
		HammingMax:     6,
		MaxGapPoints:   4,
		MinShiftVotes:  10,
	}
}

func (c Config) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// Returns one result per episode in input order, and on failure the partial findings with an error so absent segments are not conclusive
func AnalyzeSeason(ctx context.Context, cfg Config, eps []Episode) ([]Result, error) {
	results := make([]Result, len(eps))
	for i := range eps {
		results[i].MediaFileID = eps[i].MediaFileID
	}

	failed := map[int]error{}
	audio := make([]bool, len(eps))
	for i, ep := range eps {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}
		recap, intro, outro, hasAudio, err := chapterSegments(ctx, cfg, ep.Path, ep.Duration)
		if err != nil {
			failed[i] = err
			continue
		}
		audio[i] = hasAudio
		if !hasAudio {
			results[i].Skipped = "No audio stream"
		}
		results[i].Recap = recap
		results[i].Intro = intro
		results[i].Outro = outro
	}

	needIntro := make([]bool, len(eps))
	needOutro := make([]bool, len(eps))
	for i := range eps {
		needIntro[i] = audio[i] && failed[i] == nil && results[i].Intro == nil
		needOutro[i] = audio[i] && failed[i] == nil && results[i].Outro == nil
	}

	introSegs, introFps, introErr := fingerprintPass(ctx, cfg, eps, needIntro, failed,
		func(Episode) float64 { return 0 },
		cfg.IntroWindowSec, cfg.MinIntroSec, cfg.MaxIntroSec, true)
	for i, seg := range introSegs {
		if seg != nil {
			results[i].Intro = seg
		}
	}

	if introErr != nil {
		return results, introErr
	}
	if err := consensusIntroPass(ctx, cfg, eps, results, introFps, needIntro, failed); err != nil {
		return results, err
	}

	outroSegs, _, outroErr := fingerprintPass(ctx, cfg, eps, needOutro, failed,
		func(ep Episode) float64 {
			start := ep.Duration - cfg.OutroWindowSec
			if start < 0 {
				return 0
			}
			return start
		},
		cfg.OutroWindowSec, cfg.MinOutroSec, cfg.MaxOutroSec, false)
	for i, seg := range outroSegs {
		if seg != nil {
			results[i].Outro = seg
		}
	}

	if outroErr != nil {
		return results, outroErr
	}
	for i, ep := range eps {
		if !needIntro[i] || failed[i] != nil || results[i].Intro != nil || ctx.Err() != nil {
			continue
		}
		var err error
		results[i].Intro, err = silenceIntro(ctx, cfg, ep.Path)
		if err != nil {
			failed[i] = err
		}
	}

	if err := ctx.Err(); err != nil {
		return results, err
	}
	var failures []error
	for i := range results {
		results[i].Complete = failed[i] == nil
		if err := failed[i]; err != nil {
			if !errors.Is(err, ffmpegrun.ErrBusy) {
				results[i].Failure = err.Error()
			}
			failures = append(failures, fmt.Errorf("%s: %w", eps[i].Path, err))
		}
	}
	return results, errors.Join(failures...)
}

// Searches the stragglers for one confirmed intro's fingerprint with a lower vote floor, since the short snippet yields few exact votes
func consensusIntroPass(ctx context.Context, cfg Config, eps []Episode, results []Result, windowFps map[int][]uint32, eligible []bool, failed map[int]error) error {
	refIdx := -1
	for i := range results {
		if results[i].Intro != nil && results[i].Intro.Source == "fingerprint" {
			refIdx = i
			break
		}
	}
	if refIdx < 0 {
		return nil
	}
	var pending []int
	for i := range results {
		if eligible[i] && failed[i] == nil && results[i].Intro == nil {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	ref := results[refIdx].Intro
	snippet, err := extractFingerprint(ctx, cfg.FFmpegBin, eps[refIdx].Path, ref.Start, ref.End-ref.Start)
	if err != nil {
		cfg.logf("introdetect: consensus snippet extraction failed: %v", err)
		if errors.Is(err, ffmpegrun.ErrBusy) {
			return err
		}
		return ctx.Err()
	}
	if len(snippet) == 0 {
		return nil
	}

	minPoints := int(cfg.MinIntroSec / secondsPerPoint)
	minVotes := max(cfg.MinShiftVotes/2, 3)
	for _, i := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fp := windowFps[i]
		if len(fp) == 0 {
			var err error
			fp, err = extractFingerprint(ctx, cfg.FFmpegBin, eps[i].Path, 0, cfg.IntroWindowSec)
			if err != nil {
				cfg.logf("introdetect: fingerprint %s failed: %v", eps[i].Path, err)
				failed[i] = err
				continue
			}
		}
		seg, ok := matchSnippet(fp, snippet, cfg, minVotes, minPoints)
		if !ok {
			continue
		}
		results[i].Intro = seg
	}
	return nil
}

func matchSnippet(window, snippet []uint32, cfg Config, minVotes, minPoints int) (*Segment, bool) {
	r, ok := matchPair(window, snippet, cfg.HammingMax, cfg.MaxGapPoints, minVotes, minPoints)
	if !ok {
		return nil, false
	}
	segStart := float64(r.startA) * secondsPerPoint
	segEnd := float64(r.endA) * secondsPerPoint
	length := segEnd - segStart
	if length < cfg.MinIntroSec || length > cfg.MaxIntroSec {
		return nil, false
	}
	if segStart < 5 {
		segStart = 0
	}
	return &Segment{Start: segStart, End: segEnd, Source: "fingerprint"}, true
}

// Window-local seconds
type segmentCandidate struct {
	start, end float64
}

// Boundaries are per-episode medians across pairs, and the window fingerprints are returned for later passes to reuse
func fingerprintPass(ctx context.Context, cfg Config, eps []Episode, need []bool, failed map[int]error, windowStart func(Episode) float64, windowLen, minLen, maxLen float64, snapStartToZero bool) ([]*Segment, map[int][]uint32, error) {
	out := make([]*Segment, len(eps))
	fps := map[int][]uint32{}

	var idxs []int
	for i := range eps {
		if need[i] && failed[i] == nil {
			idxs = append(idxs, i)
		}
	}
	if len(idxs) < 2 {
		return out, fps, ctx.Err()
	}

	for _, i := range idxs {
		if ctx.Err() != nil {
			return out, fps, ctx.Err()
		}
		fp, err := extractFingerprint(ctx, cfg.FFmpegBin, eps[i].Path, windowStart(eps[i]), windowLen)
		if err != nil {
			if ctx.Err() != nil {
				return out, fps, ctx.Err()
			}
			cfg.logf("introdetect: fingerprint %s failed: %v", eps[i].Path, err)
			failed[i] = err
			continue
		}
		fps[i] = fp
	}

	minPoints := int(minLen / secondsPerPoint)
	candidates, ok := pairCandidates(ctx, cfg, idxs, fps, minPoints)
	if !ok {
		return out, fps, ctx.Err()
	}

	for i, cands := range candidates {
		cands = dropLengthOutliers(cands, 16*secondsPerPoint)
		if len(cands) == 0 {
			continue
		}
		start := medianOf(cands, func(c segmentCandidate) float64 { return c.start })
		end := medianOf(cands, func(c segmentCandidate) float64 { return c.end })
		segStart := windowStart(eps[i]) + start
		segEnd := windowStart(eps[i]) + end
		length := segEnd - segStart
		if length < minLen || length > maxLen {
			continue
		}
		if snapStartToZero && segStart < 5 {
			segStart = 0
		}
		out[i] = &Segment{Start: segStart, End: segEnd, Source: "fingerprint"}
	}
	return out, fps, ctx.Err()
}

// The pair count is quadratic, so ctx is checked per pair and expiry returns false with the partial votes
func pairCandidates(ctx context.Context, cfg Config, idxs []int, fps map[int][]uint32, minPoints int) (map[int][]segmentCandidate, bool) {
	candidates := map[int][]segmentCandidate{}
	for a := range idxs {
		for b := a + 1; b < len(idxs); b++ {
			if ctx.Err() != nil {
				return candidates, false
			}
			i, j := idxs[a], idxs[b]
			if fps[i] == nil || fps[j] == nil {
				continue
			}
			r, ok := matchPair(fps[i], fps[j], cfg.HammingMax, cfg.MaxGapPoints, cfg.MinShiftVotes, minPoints)
			if !ok {
				continue
			}
			candidates[i] = append(candidates[i], segmentCandidate{
				start: float64(r.startA) * secondsPerPoint,
				end:   float64(r.endA) * secondsPerPoint,
			})
			candidates[j] = append(candidates[j], segmentCandidate{
				start: float64(r.startB) * secondsPerPoint,
				end:   float64(r.endB) * secondsPerPoint,
			})
		}
	}
	return candidates, true
}

// Drops candidates more than tolerance seconds off the median length, so one bad pair cannot skew the aggregate
func dropLengthOutliers(cands []segmentCandidate, tolerance float64) []segmentCandidate {
	if len(cands) < 3 {
		return cands
	}
	medianLen := medianOf(cands, func(c segmentCandidate) float64 { return c.end - c.start })
	kept := cands[:0]
	for _, c := range cands {
		length := c.end - c.start
		if length >= medianLen-tolerance && length <= medianLen+tolerance {
			kept = append(kept, c)
		}
	}
	return kept
}

func medianOf(cands []segmentCandidate, value func(segmentCandidate) float64) float64 {
	values := make([]float64, len(cands))
	for i, c := range cands {
		values[i] = value(c)
	}
	sort.Float64s(values)
	mid := len(values) / 2
	if len(values)%2 == 1 {
		return values[mid]
	}
	return (values[mid-1] + values[mid]) / 2
}
