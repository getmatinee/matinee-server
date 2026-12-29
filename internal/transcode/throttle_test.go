// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the encoder-lead throttle band normalization

package transcode

import "testing"

func TestNormalizeThrottleBand(t *testing.T) {
	cases := []struct {
		name                        string
		high, low, seek             int
		wantHigh, wantLow, wantSeek int
	}{
		{"all unset uses defaults", 0, 0, 0, defaultAheadHigh, defaultAheadLow, defaultSeekThreshold},
		{"valid custom band kept", 24, 14, 30, 24, 14, 30},
		{"partial fills defaults", 0, 0, 40, defaultAheadHigh, defaultAheadLow, 40},
		{"low >= high falls back", 8, 8, 20, defaultAheadHigh, defaultAheadLow, defaultSeekThreshold},
		{"high >= seek falls back", 20, 10, 20, defaultAheadHigh, defaultAheadLow, defaultSeekThreshold},
		{"negative low falls back to default low", 16, -1, 20, 16, defaultAheadLow, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			high, low, seek := normalizeThrottleBand(tc.high, tc.low, tc.seek)
			if high != tc.wantHigh || low != tc.wantLow || seek != tc.wantSeek {
				t.Fatalf("normalizeThrottleBand(%d,%d,%d) = %d/%d/%d, want %d/%d/%d",
					tc.high, tc.low, tc.seek, high, low, seek, tc.wantHigh, tc.wantLow, tc.wantSeek)
			}
			if !(0 < low && low < high && high < seek) {
				t.Fatalf("result band %d/%d/%d violates 0 < low < high < seek", low, high, seek)
			}
		})
	}
}
