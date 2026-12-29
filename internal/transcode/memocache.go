// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Bounded lookup cache for probe, keyframe and sidecar results, where validation is the caller's rule and eviction is not

package transcode

import "sync"

type memoEntry[V any] struct {
	value    V
	lastUsed int64
}

// Least-recently-used, because a library scan's working set is the handful of files being touched right now
type memoCache[K comparable, V any] struct {
	mu      sync.Mutex
	limit   int
	uses    int64
	entries map[K]memoEntry[V]
}

func newMemoCache[K comparable, V any](limit int) *memoCache[K, V] {
	return &memoCache[K, V]{limit: limit, entries: map[K]memoEntry[V]{}}
}

// valid tells whether a present value is still good, and a hit refreshes the entry's place in the eviction order
func (c *memoCache[K, V]) get(key K, valid func(V) bool) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !valid(e.value) {
		var zero V
		return zero, false
	}
	e.lastUsed = c.nextUseLocked()
	c.entries[key] = e
	return e.value, true
}

func (c *memoCache[K, V]) put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.limit {
		c.evictOldestLocked()
	}
	c.entries[key] = memoEntry[V]{value: value, lastUsed: c.nextUseLocked()}
}

// Uses are counted, since two uses inside one tick of a coarse clock would tie and leave the eviction to map order
func (c *memoCache[K, V]) nextUseLocked() int64 {
	c.uses++
	return c.uses
}

func (c *memoCache[K, V]) evictOldestLocked() {
	var oldestKey K
	var oldest int64
	first := true
	for k, e := range c.entries {
		if first || e.lastUsed < oldest {
			oldestKey, oldest, first = k, e.lastUsed, false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}
