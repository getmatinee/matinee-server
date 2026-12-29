// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Covers the eviction order and the slack that keeps a playing session from losing the segments it is about to serve

package transcode

import (
	"errors"
	"testing"
	"time"
)

func item(path string, size int64, minutesOld int, keep bool) prunable {
	return prunable{
		path:    path,
		size:    size,
		modTime: time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC).Add(-time.Duration(minutesOld) * time.Minute),
		keep:    keep,
	}
}

func TestPruneOldestEvictsOldestFirst(t *testing.T) {
	items := []prunable{
		item("new", 100, 1, false),
		item("old", 100, 30, false),
		item("mid", 100, 10, false),
	}
	var removed []string
	left := pruneOldest(items, 300, 150, 0, func(p string) error {
		removed = append(removed, p)
		return nil
	})
	if left != 100 {
		t.Fatalf("total left = %d, want 100", left)
	}
	if len(removed) != 2 || removed[0] != "old" || removed[1] != "mid" {
		t.Fatalf("removed = %v, want [old mid]", removed)
	}
}

func TestPruneOldestKeepsLiveUnderSlack(t *testing.T) {
	items := []prunable{
		item("live", 100, 60, true),
		item("cold", 100, 1, false),
	}
	var removed []string
	left := pruneOldest(items, 200, 100, 100, func(p string) error {
		removed = append(removed, p)
		return nil
	})
	if len(removed) != 1 || removed[0] != "cold" {
		t.Fatalf("removed = %v, want [cold] only", removed)
	}
	if left != 100 {
		t.Fatalf("total left = %d, want 100", left)
	}
}

func TestPruneOldestEvictsLiveWhenFarOverBudget(t *testing.T) {
	items := []prunable{
		item("live-a", 100, 60, true),
		item("live-b", 100, 1, true),
	}
	var removed []string
	pruneOldest(items, 200, 50, 20, func(p string) error {
		removed = append(removed, p)
		return nil
	})
	if len(removed) != 2 || removed[0] != "live-a" {
		t.Fatalf("removed = %v, want the oldest live entry first and both gone", removed)
	}
}

func TestPruneOldestWithoutSlackEvictsLive(t *testing.T) {
	items := []prunable{item("live", 100, 1, true)}
	var removed []string
	pruneOldest(items, 100, 50, 0, func(p string) error {
		removed = append(removed, p)
		return nil
	})
	if len(removed) != 1 {
		t.Fatalf("removed = %v, want the live entry gone when the caller passes no slack", removed)
	}
}

func TestPruneOldestKeepsFailedRemovalsCounted(t *testing.T) {
	items := []prunable{
		item("locked", 100, 30, false),
		item("free", 100, 10, false),
	}
	left := pruneOldest(items, 200, 100, 0, func(p string) error {
		if p == "locked" {
			return errors.New("busy")
		}
		return nil
	})
	if left != 100 {
		t.Fatalf("total left = %d, want the undeleted file still counted", left)
	}
}

func TestPruneOldestUnderBudgetRemovesNothing(t *testing.T) {
	items := []prunable{item("a", 10, 5, false)}
	called := false
	pruneOldest(items, 10, 100, 0, func(string) error {
		called = true
		return nil
	})
	if called {
		t.Fatal("removed a file while under budget")
	}
}
