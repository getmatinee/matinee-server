// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Covers the races around closing the gate, which is what keeps shutdown from leaving ffmpegs behind

package workgroup

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestWorkGateWaitsForInFlightWork(t *testing.T) {
	var g Gate
	if !g.Enter() {
		t.Fatal("enter on a fresh gate was refused")
	}
	done := make(chan bool, 1)
	go func() { done <- g.CloseAndWait(context.Background()) }()

	select {
	case <-done:
		t.Fatal("closeAndWait returned while work was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	g.Leave()
	if !<-done {
		t.Fatal("closeAndWait reported work left running after it drained")
	}
}

func TestWorkGateRefusesWorkOnceClosed(t *testing.T) {
	var g Gate
	g.CloseAndWait(context.Background())
	if g.Enter() {
		t.Fatal("a closed gate accepted new work")
	}
}

// sync.WaitGroup panics on this case, and it is the reason the type exists
func TestWorkGateAllowsStartWhileWaiting(t *testing.T) {
	var g Gate
	if !g.Enter() {
		t.Fatal("first enter was refused")
	}
	waiting := make(chan bool, 1)
	go func() { waiting <- g.Wait(context.Background()) }()
	time.Sleep(20 * time.Millisecond)

	if !g.Enter() {
		t.Fatal("second enter was refused while a waiter was parked")
	}
	g.Leave()
	select {
	case <-waiting:
		t.Fatal("wait returned while the second worker was still in flight")
	case <-time.After(20 * time.Millisecond):
	}
	g.Leave()
	if !<-waiting {
		t.Fatal("wait reported work left running after it drained")
	}
}

func TestWorkGateWaitGivesUpOnContext(t *testing.T) {
	var g Gate
	g.Enter()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if g.CloseAndWait(ctx) {
		t.Fatal("closeAndWait claimed a drain it never saw")
	}
	g.Leave()
}

func TestWorkGateEmptyWaitReturnsImmediately(t *testing.T) {
	var g Gate
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !g.Wait(ctx) {
		t.Fatal("wait on an idle gate did not report drained")
	}
}

func TestWorkGateConcurrentEnterLeave(t *testing.T) {
	var g Gate
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if g.Enter() {
				time.Sleep(time.Millisecond)
				g.Leave()
			}
		})
	}
	if !g.CloseAndWait(context.Background()) {
		t.Fatal("closeAndWait did not drain")
	}
	wg.Wait()
}

func TestWorkGateReopensAndStillCountsWorkInFlight(t *testing.T) {
	var g Gate
	if !g.Enter() {
		t.Fatal("an open gate refused work")
	}
	g.Close()
	if g.Enter() {
		t.Fatal("a closed gate admitted work")
	}
	g.Open()
	if !g.Enter() {
		t.Fatal("a reopened gate refused work")
	}
	g.Leave()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if g.Wait(ctx) {
		t.Fatal("reopening forgot the work that was already in flight")
	}
	g.Leave()
	if !g.Wait(context.Background()) {
		t.Fatal("the gate did not drain once all work left")
	}
}
