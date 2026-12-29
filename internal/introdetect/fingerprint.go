// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Chromaprint fingerprint extraction via ffmpeg's chromaprint muxer

package introdetect

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// 4096-sample FFT window with 2/3 overlap at 11025 Hz, hopping 1365 samples per point
const secondsPerPoint = 1365.0 / 11025.0

// Decodes dur seconds from start of the file's first audio stream into raw chromaprint sub-fingerprints
func extractFingerprint(ctx context.Context, ffmpegBin, path string, start, dur float64) ([]uint32, error) {
	args := ffmpegrun.BatchArgs(
		"-ss", fmt.Sprintf("%.3f", start),
		"-t", fmt.Sprintf("%.3f", dur),
		"-i", path,
		"-map", "0:a:0",
		"-ac", "1", "-ar", "11025",
		"-f", "chromaprint", "-fp_format", "raw",
		"pipe:1",
	)
	out, err := ffmpegrun.Output(ctx, ffmpegBin, args, ffmpegrun.Analysis)
	if err != nil {
		return nil, err
	}
	return parseRawFingerprint(out), nil
}

// Little-endian 32-bit sub-fingerprints, and a truncated tail is dropped
func parseRawFingerprint(out []byte) []uint32 {
	out = out[:len(out)-len(out)%4]
	fp := make([]uint32, len(out)/4)
	for i := range fp {
		fp[i] = binary.LittleEndian.Uint32(out[i*4:])
	}
	return fp
}
