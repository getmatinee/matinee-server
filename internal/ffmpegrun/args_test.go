// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The live writers take throttle commands on stdin while every other run must not wait on it

package ffmpegrun

import (
	"slices"
	"testing"
)

func TestOnlyBatchRunsCloseStdin(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		closed bool
	}{
		{"a batch run closes stdin", BatchArgs("-y"), true},
		{"a live writer keeps stdin for its throttle", QuietArgs("-y"), false},
	}
	for _, tc := range cases {
		if slices.Contains(tc.args, "-nostdin") != tc.closed {
			t.Errorf("%s: %v", tc.name, tc.args)
		}
		if !slices.Equal(tc.args[:3], []string{"-hide_banner", "-loglevel", "error"}) || tc.args[len(tc.args)-1] != "-y" {
			t.Errorf("%s: lost the quiet preamble or the caller's arguments: %v", tc.name, tc.args)
		}
	}
}
