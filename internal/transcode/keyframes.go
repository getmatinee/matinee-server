// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Keyframe index for the live remux path, where "-c:v copy" can only split on source keyframes, so they are the segment grid

package transcode

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

const (
	remuxMaxKeyframeGap = 12.0
	remuxMinMedianGap   = 0.5
	remuxMaxSegments    = 20000
	keyframeCacheLimit  = 256
)

type keyframeCacheEntry struct {
	size      int64
	mtime     int64
	times     []float64
	truncated bool
}

var keyframeCache = newMemoCache[string, keyframeCacheEntry](keyframeCacheLimit)

var errTooManyKeyframes = errors.New("keyframe list exceeds the segment cap")

// Cached by path with size and mtime, so a replaced file is probed again
func probeKeyframes(ctx context.Context, ffprobePath, path string) ([]float64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	if e, ok := keyframeCache.get(path, func(e keyframeCacheEntry) bool {
		return e.size == info.Size() && e.mtime == info.ModTime().Unix()
	}); ok {
		if e.truncated {
			return nil, errTooManyKeyframes
		}
		return e.times, nil
	}

	var times []float64
	var truncated bool
	err = ffmpegrun.ScanOutput(ctx, ffprobeBin(ffprobePath), ffmpegrun.QuietArgs(
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time,flags",
		"-of", "csv=p=0",
		path,
	), ffmpegrun.Playback, func(reader io.Reader) error {
		var err error
		times, truncated, err = parseKeyframeCSV(reader)
		return err
	})
	if err != nil {
		return nil, err
	}

	entry := keyframeCacheEntry{size: info.Size(), mtime: info.ModTime().Unix(), truncated: truncated}
	if !truncated {
		entry.times = times
	}
	keyframeCache.put(path, entry)
	if truncated {
		return nil, errTooManyKeyframes
	}
	return times, nil
}

// ok is false when the source's GOP structure disqualifies remuxing
func remuxGrid(times []float64, duration float64) ([]float64, bool) {
	if len(times) < 2 || len(times) > remuxMaxSegments {
		return nil, false
	}
	gaps := make([]float64, 0, len(times))
	for i := 1; i < len(times); i++ {
		gap := times[i] - times[i-1]
		if gap > remuxMaxKeyframeGap {
			return nil, false
		}
		gaps = append(gaps, gap)
	}
	if duration > 0 && duration-times[len(times)-1] > remuxMaxKeyframeGap {
		return nil, false
	}
	mid := len(gaps) / 2
	sort.Float64s(gaps)
	if gaps[mid] < remuxMinMedianGap {
		return nil, false
	}
	return times, true
}

// Times are clamped to non-decreasing, or the grid would run backwards
func parseKeyframeCSV(reader io.Reader) ([]float64, bool, error) {
	var times []float64
	truncated := false
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 2 || !strings.Contains(fields[1], "K") {
			continue
		}
		t, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(t) || math.IsInf(t, 0) || t < 0 {
			continue
		}
		// Draining the rest of the output keeps ffprobe off a closed pipe
		if len(times) >= remuxMaxSegments {
			truncated = true
			continue
		}
		times = append(times, t)
	}
	for i := 1; i < len(times); i++ {
		if times[i] < times[i-1] {
			times[i] = times[i-1]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, err
	}
	return times, truncated, nil
}
