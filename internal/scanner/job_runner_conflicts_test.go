// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the concurrent-job conflict rules and the throttle that keeps per-item progress off the database

package scanner

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Provider budgets are shared through the metadata throttles, so two libraries of one type may run side by side
func TestClaimsConflict(t *testing.T) {
	library := uuid.New()
	if !claimsConflict(jobClaim{libraryID: library}, jobClaim{libraryID: library}) {
		t.Errorf("a scan and a refresh of one library must serialize")
	}
	if claimsConflict(jobClaim{libraryID: uuid.New()}, jobClaim{libraryID: uuid.New()}) {
		t.Errorf("jobs on two libraries must run concurrently, whatever their type")
	}
}

func TestJobProgressWritesAreThrottled(t *testing.T) {
	r := New(Deps{})
	jobID := uuid.New()
	if !r.progressDue(jobID) {
		t.Fatal("the first report of a job must reach the row")
	}
	if r.progressDue(jobID) {
		t.Error("a report inside the interval must not write again")
	}
	if !r.progressDue(uuid.New()) {
		t.Error("another job keeps its own budget")
	}
	r.releaseClaim(jobID)
	if !r.progressDue(jobID) {
		t.Error("finishing a job must drop its throttle entry")
	}
}

// The row only takes the log at completion, so a running job is read out of memory
func TestRunningJobLogIsReadableBeforeCompletion(t *testing.T) {
	r := New(Deps{})
	jobID := uuid.New()
	if _, _, ok := r.JobLog(jobID); ok {
		t.Fatal("a job that never ran reported a log")
	}

	r.jobLogWriter(r.beginJobLog(jobID)).Infof("indexing")
	live, entries, ok := r.JobLog(jobID)
	if !ok || entries != 1 || !strings.HasSuffix(live, " - indexing\n") {
		t.Errorf("the running log read %q with %d entries (%v), want the written line", live, entries, ok)
	}

	if final := r.endJobLog(jobID); final != live {
		t.Errorf("the finished log was %q, want %q", final, live)
	}
	if _, _, ok := r.JobLog(jobID); ok {
		t.Error("a finished job kept its log in memory")
	}
}

// Messages spanning lines stay one entry
func TestJobLogSinceHandsOutOnlyNewEntries(t *testing.T) {
	r := New(Deps{})
	jobID := uuid.New()
	logf := r.jobLogWriter(r.beginJobLog(jobID))
	logf.Infof("first")
	logf.Warnf("second line one\nsecond line two")
	_, seen, _ := r.JobLog(jobID)
	logf.Infof("third")

	entries, total, ok := r.JobLogSince(jobID, seen)
	if !ok || seen != 2 || total != 3 {
		t.Fatalf("seen=%d total=%d ok=%v, want 2 then 3", seen, total, ok)
	}
	if len(entries) != 1 || !strings.HasSuffix(entries[0], " - third\n") {
		t.Errorf("new entries = %q, want only the third", entries)
	}
	if all, _, _ := r.JobLogSince(jobID, 0); len(all) != 3 || !strings.HasSuffix(all[1], "second line two\n") {
		t.Errorf("every entry = %q, want three with the two-line message as one", all)
	}
	if entries, total, _ := r.JobLogSince(jobID, total); len(entries) != 0 || total != 3 {
		t.Errorf("a reader that has everything got %q and total %d", entries, total)
	}
}
