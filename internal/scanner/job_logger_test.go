// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the level a scan job states on each line and what reaches the per-job log versus the server log

package scanner

import (
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

// The log viewer buckets on these four exact strings, and an unknown level silently renders as info
func TestJobLoggerUsesTheLevelsTheViewerKnows(t *testing.T) {
	var levels []string
	logf := jobLogger(func(level, _ string) { levels = append(levels, level) })
	logf.Debugf("a")
	logf.Infof("b")
	logf.Warnf("c")
	logf.Errorf("d")
	logf.Summaryf(0, 1, "e")
	logf.Summaryf(3, 0, "f")

	want := []string{"debug", "info", "warn", "error", "info", "error"}
	if strings.Join(levels, ",") != strings.Join(want, ",") {
		t.Errorf("levels = %v, want %v", levels, want)
	}
}

func TestJobLoggerKeepsTheStatedLevel(t *testing.T) {
	var level string
	logf := jobLogger(func(l, _ string) { level = l })
	logf.Debugf("Indexed %s", "Failed to Launch (2006)")
	if level != "debug" {
		t.Errorf("level = %q, want debug", level)
	}
}

func TestJobLogKeepsEveryLineAndHidesDebugFromTheBuffer(t *testing.T) {
	for _, debugOn := range []bool{false, true} {
		log := &runningJobLog{}
		r := &Scanner{deps: Deps{DebugEnabled: func() bool { return debugOn }}}
		before := len(logbuffer.Snapshot(0))
		logf := r.jobLogWriter(log)
		logf.Debugf("Skipping %s", "quiet.mkv")
		logf.Warnf("Could not read an episode number from %d files", 3)

		lines := strings.Count(log.text.String(), "\n")
		if lines != 2 {
			t.Errorf("debug %v: the job log holds %d lines, want both", debugOn, lines)
		}
		grew := len(logbuffer.Snapshot(0)) - before
		want := 1
		if debugOn {
			want = 2
		}
		if grew != want {
			t.Errorf("debug %v: the server log grew by %d, want %d", debugOn, grew, want)
		}
	}
}
