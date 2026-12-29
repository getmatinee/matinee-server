// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Cuts an extracted WebVTT track into the segments the subtitle playlist declares and moves its cues by a viewer's timing offset

package stream

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Cue timestamps stay absolute under -copyts, so the map is an identity, which ExoPlayer requires and hls.js infers
const webVTTSegmentHeader = "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000\n"

// The window is half-open, and a cue straddling a boundary lands in both segments so it never vanishes at the seam
func SliceWebVTT(source string, start, end float64) string {
	var b strings.Builder
	b.WriteString(webVTTSegmentHeader)
	for _, block := range splitBlocks(source) {
		from, to, ok := cueRange(block)
		if !ok {
			continue
		}
		if to <= start || from >= end {
			continue
		}
		b.WriteString("\n")
		b.WriteString(block)
		b.WriteString("\n")
	}
	return b.String()
}

// Positive offsets show every cue later. A cue pushed wholly before zero is dropped and one pushed across zero starts at zero
func ShiftWebVTT(source string, offset float64) string {
	if offset == 0 {
		return source
	}
	var b strings.Builder
	b.WriteString("WEBVTT\n")
	for _, block := range splitBlocks(source) {
		lines := strings.Split(block, "\n")
		keep := true
		for i, line := range lines {
			from, to, ok := parseTimings(line)
			if !ok {
				continue
			}
			from, to = from+offset, to+offset
			if to <= 0 {
				keep = false
				break
			}
			_, rest, _ := strings.Cut(line, "-->")
			rest = strings.TrimSpace(rest)
			settings := ""
			if space := strings.IndexAny(rest, " \t"); space >= 0 {
				settings = rest[space:]
			}
			lines[i] = formatTimestamp(max(from, 0)) + " --> " + formatTimestamp(to) + settings
			break
		}
		if !keep {
			continue
		}
		b.WriteString("\n")
		b.WriteString(strings.Join(lines, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

func formatTimestamp(seconds float64) string {
	millis := int64(math.Round(seconds * 1000))
	return fmt.Sprintf("%02d:%02d:%02d.%03d", millis/3600000, millis/60000%60, millis/1000%60, millis%1000)
}

func splitBlocks(source string) []string {
	normalized := strings.ReplaceAll(source, "\r\n", "\n")
	raw := strings.Split(normalized, "\n\n")
	blocks := make([]string, 0, len(raw))
	for i, block := range raw {
		block = strings.Trim(block, "\n")
		if block == "" {
			continue
		}
		if i == 0 && strings.HasPrefix(block, "WEBVTT") {
			continue
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// Blocks without a timing line are comments or style blocks and belong to no segment
func cueRange(block string) (float64, float64, bool) {
	for line := range strings.SplitSeq(block, "\n") {
		from, to, ok := parseTimings(line)
		if ok {
			return from, to, true
		}
	}
	return 0, 0, false
}

func parseTimings(line string) (float64, float64, bool) {
	start, end, ok := strings.Cut(line, "-->")
	if !ok {
		return 0, 0, false
	}
	from, ok := parseTimestamp(strings.TrimSpace(start))
	if !ok {
		return 0, 0, false
	}
	rest := strings.TrimSpace(end)
	// Cue settings such as "line:90%" follow the end timestamp
	if space := strings.IndexAny(rest, " \t"); space >= 0 {
		rest = rest[:space]
	}
	to, ok := parseTimestamp(rest)
	if !ok {
		return 0, 0, false
	}
	return from, to, true
}

// Accepts both WebVTT spellings, mm:ss.mmm and hh:mm:ss.mmm
func parseTimestamp(value string) (float64, bool) {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var total float64
	for _, part := range parts[:len(parts)-1] {
		n, err := strconv.Atoi(part)
		if err != nil {
			return 0, false
		}
		total = total*60 + float64(n)
	}
	seconds, err := strconv.ParseFloat(strings.Replace(parts[len(parts)-1], ",", ".", 1), 64)
	if err != nil {
		return 0, false
	}
	return total*60 + seconds, true
}

func SegmentWindow(durations []float64, index int) (float64, float64, error) {
	if index < 0 || index >= len(durations) {
		return 0, 0, fmt.Errorf("segment %d out of range", index)
	}
	var start float64
	for i := range index {
		start += durations[i]
	}
	return start, start + durations[index], nil
}
