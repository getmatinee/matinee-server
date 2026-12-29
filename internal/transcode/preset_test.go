// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Software encode sizing, where the thread floor is measured since one thread does 1080p veryfast at only 0.78x realtime

package transcode

import "testing"

func TestLiveEncodeThreadsNeverDropsBelowTwo(t *testing.T) {
	for _, cores := range []int{1, 2, 3, 4, 6, 8, 16, 32, 64} {
		for _, writers := range []int{1, 2, 4, 6} {
			if got := liveEncodeThreads(cores, writers); got < 2 {
				t.Errorf("liveEncodeThreads(%d, %d) = %d, want at least 2", cores, writers, got)
			}
		}
	}
}

func TestLiveEncodeThreads(t *testing.T) {
	cases := []struct {
		cores   int
		writers int
		want    int
	}{
		{1, 2, 2},
		{2, 2, 2},
		{4, 2, 2},
		{8, 4, 4},
		{16, 6, 5},
		{32, 6, 6},
		{64, 6, 6},
		// Many writers on a small host share it rather than each taking half
		{8, 8, 2},
	}
	for _, tc := range cases {
		if got := liveEncodeThreads(tc.cores, tc.writers); got != tc.want {
			t.Errorf("liveEncodeThreads(%d cores, %d writers) = %d, want %d", tc.cores, tc.writers, got, tc.want)
		}
	}
}

func TestFilterThreads(t *testing.T) {
	if got := filterThreads(true, 8); got != 1 {
		t.Errorf("filterThreads for hardware = %d, want 1", got)
	}
	if got := filterThreads(false, 2); got != 2 {
		t.Errorf("filterThreads for software = %d, want it to follow the encode threads", got)
	}
	if got := filterThreads(false, 16); got != 4 {
		t.Errorf("filterThreads for software = %d, want it capped at 4", got)
	}
}

func TestAutoSoftwarePreset(t *testing.T) {
	cases := map[int]string{1: "superfast", 2: "superfast", 3: "superfast", 4: "superfast", 6: "veryfast", 16: "veryfast"}
	for cores, want := range cases {
		if got := autoSoftwarePreset(cores); got != want {
			t.Errorf("autoSoftwarePreset(%d) = %q, want %q", cores, got, want)
		}
	}
}

// Only ever faster and stopping at the fastest rung, so a session that keeps falling behind cannot walk off the end or oscillate
func TestStepPreset(t *testing.T) {
	cases := []struct {
		base  string
		steps int
		want  string
	}{
		{"veryfast", 0, "veryfast"},
		{"veryfast", 1, "superfast"},
		{"veryfast", 2, "superfast"},
		{"veryfast", 9, "superfast"},
		{"medium", 1, "fast"},
		{"superfast", 1, "superfast"},
		{"nonsense", 0, "superfast"},
	}
	for _, tc := range cases {
		if got := stepPreset(tc.base, tc.steps); got != tc.want {
			t.Errorf("stepPreset(%q, %d) = %q, want %q", tc.base, tc.steps, got, tc.want)
		}
	}
}

func TestValidSoftwarePreset(t *testing.T) {
	for _, ok := range []string{"medium", "fast", "faster", "veryfast", "superfast"} {
		if !ValidSoftwarePreset(ok) {
			t.Errorf("%q must be selectable", ok)
		}
	}
	// Anything slower would stall every session the way a wrong hardware override does, and ultrafast blocks
	for _, bad := range []string{"", "auto", "slow", "slower", "veryslow", "placebo", "ultrafast", "nonsense"} {
		if ValidSoftwarePreset(bad) {
			t.Errorf("%q must not be selectable", bad)
		}
	}
}

func TestAtFastestPreset(t *testing.T) {
	if !atFastestPreset("superfast") {
		t.Error("superfast is the fastest rung")
	}
	if atFastestPreset("veryfast") {
		t.Error("veryfast still has room to give")
	}
}

func TestNoPathReachesUltrafast(t *testing.T) {
	for cores := 1; cores <= 64; cores++ {
		if autoSoftwarePreset(cores) == "ultrafast" {
			t.Errorf("autoSoftwarePreset(%d) picked ultrafast", cores)
		}
	}
	for _, base := range softwarePresets {
		for steps := 0; steps <= 8; steps++ {
			if stepPreset(base, steps) == "ultrafast" {
				t.Errorf("stepPreset(%q, %d) reached ultrafast", base, steps)
			}
		}
	}
}
