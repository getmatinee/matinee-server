// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the shared lookup cache

package transcode

import "testing"

func alwaysValid(int) bool { return true }

func TestMemoCacheServesAndValidates(t *testing.T) {
	c := newMemoCache[string, int](4)
	c.put("a", 1)

	if got, ok := c.get("a", alwaysValid); !ok || got != 1 {
		t.Errorf("get = %d %v, want 1 true", got, ok)
	}
	if _, ok := c.get("missing", alwaysValid); ok {
		t.Error("an absent key must miss")
	}
	// Stale entries miss even though present, which is how a replaced file gets re-probed
	if _, ok := c.get("a", func(int) bool { return false }); ok {
		t.Error("an entry the caller rejects must miss")
	}
}

func TestMemoCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newMemoCache[string, int](3)
	c.put("a", 1)
	c.put("b", 2)
	c.put("c", 3)

	// Touching a makes b the least recently used
	if _, ok := c.get("a", alwaysValid); !ok {
		t.Fatal("a should still be cached")
	}
	c.put("d", 4)

	if _, ok := c.get("b", alwaysValid); ok {
		t.Error("the least recently used entry survived eviction")
	}
	for _, key := range []string{"a", "c", "d"} {
		if _, ok := c.get(key, alwaysValid); !ok {
			t.Errorf("%s was evicted, want it kept", key)
		}
	}
}

// Overwriting must not evict, or a hot file being re-probed pushes out an unrelated entry every time
func TestMemoCacheOverwriteDoesNotEvict(t *testing.T) {
	c := newMemoCache[string, int](2)
	c.put("a", 1)
	c.put("b", 2)
	c.put("a", 10)

	if got, _ := c.get("a", alwaysValid); got != 10 {
		t.Errorf("a = %d, want the overwritten 10", got)
	}
	if _, ok := c.get("b", alwaysValid); !ok {
		t.Error("an overwrite must not evict another key")
	}
}
