// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Capacity changes and cancellation preserve queued order without leaking reservations

package workgroup

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestRenderLimitIncreaseWakesWaitersAndCancellationDoesNotReserve(t *testing.T) {
	l := NewLimiter(1)
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- l.Acquire(ctx) }()
	l.SetLimit(2)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	l.Release()
	l.Release()
	cancel()
	if err := l.Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled work reserved capacity: %v", err)
	}
	if l.active != 0 {
		t.Fatalf("leaked %d reservations", l.active)
	}
}

func TestWaitingWorkRunsBeforeThePreviousOwnerReacquires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLimiter(1)
		if err := l.Acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		order := make(chan string, 2)
		go func() {
			if err := l.Acquire(t.Context()); err != nil {
				t.Error(err)
				return
			}
			order <- "waiting"
			l.Release()
		}()
		synctest.Wait()
		l.Release()
		if err := l.Acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		order <- "returning"
		l.Release()
		synctest.Wait()
		if got := <-order; got != "waiting" {
			t.Fatalf("%s work jumped ahead of the queue", got)
		}
	})
}

func TestCancellationReturnsQueuedAndGrantedReservations(t *testing.T) {
	for _, grantFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			l := NewLimiter(1)
			if err := l.Acquire(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- l.Acquire(ctx) }()
			synctest.Wait()
			if grantFirst {
				l.Release()
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled waiter acquired capacity: %v", err)
			}
			if !grantFirst {
				l.Release()
			}
			if l.active != 0 || len(l.waiters) != 0 {
				t.Fatalf("cancelled waiter retained capacity, active=%d waiting=%d", l.active, len(l.waiters))
			}
		})
	}
}

func TestLowerLimitWaitsForExistingReservationsToDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLimiter(2)
		for range 2 {
			if err := l.Acquire(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		acquired := make(chan error, 1)
		go func() { acquired <- l.Acquire(t.Context()) }()
		synctest.Wait()
		l.SetLimit(1)
		l.Release()
		synctest.Wait()
		select {
		case err := <-acquired:
			t.Fatalf("new work exceeded the lowered limit: %v", err)
		default:
		}
		l.Release()
		if err := <-acquired; err != nil {
			t.Fatal(err)
		}
		l.Release()
	})
}
