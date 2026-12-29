// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a panicking background job leaves the process, the shutdown drain and the next tick intact

package api

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

func TestBackgroundPanicsBecomeAlertsAndReleaseTheGate(t *testing.T) {
	s := &Server{}
	if !s.startBackground(func() { panic("unexpected provider answer") }) {
		t.Fatal("background work was refused")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !s.backgroundWork.Wait(ctx) {
		t.Fatal("the panicking callback never left the gate")
	}
	alerted := false
	for _, entry := range logbuffer.RecentAlerts(time.Minute) {
		alerted = alerted || (strings.Contains(entry.Message, "background job crashed") && entry.Code == "alerts.backgroundJobCrashed")
	}
	if !alerted {
		t.Error("the panic raised no admin alert")
	}
}

func TestAPeriodicJobRunsAgainAfterItPanicked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{background: ctx, backgroundCancel: cancel}
	var runs atomic.Int32
	s.startPeriodicWorker(time.Millisecond, time.Millisecond, func() {
		if runs.Add(1) == 1 {
			panic("first tick")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for runs.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	s.backgroundWork.Wait(wait)
	if runs.Load() < 2 {
		t.Fatalf("the job ran %d times, the panic ended its schedule", runs.Load())
	}
}
