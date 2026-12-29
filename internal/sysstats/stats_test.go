// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the processor share between two samples

package sysstats

import "testing"

func TestBusyShareBetweenTwoSamples(t *testing.T) {
	cases := []struct {
		name        string
		idle, total uint64
		want        float64
	}{
		{"half of the time idle", 50, 100, 50},
		{"never idle", 0, 400, 100},
		{"always idle", 400, 400, 0},
		{"no time passed between the samples", 0, 0, 0},
		{"an idle counter ahead of the total reads as idle, not as a wrapped number", 120, 100, 0},
	}
	for _, tc := range cases {
		if got := busyPercent(tc.idle, tc.total); got != tc.want {
			t.Errorf("%s: busyPercent(%d, %d) = %v, want %v", tc.name, tc.idle, tc.total, got, tc.want)
		}
	}
}
