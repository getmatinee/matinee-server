// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Candidate lists of the forgiving search, kept for a minute so the requests of one typed search read the titles once

package api

import (
	"fmt"
	"sync"
	"time"
)

const (
	searchCandidateTTL  = time.Minute
	searchCandidateMax  = 32
	searchCandidateRows = 1_000_000
)

// Keyed by the scope query and its arguments, so two accounts never share a list. A ttl of zero keeps nothing
type searchCandidates struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]searchCandidateList
}

type searchCandidateList struct {
	loaded time.Time
	rows   int
	list   any
}

// Matches are reread through the scope of the caller, so a list that outlived a revoked grant shows nothing the caller may not see
func cachedCandidates[T any](cache *searchCandidates, kind, scope string, args []any, load func() ([]T, error)) ([]T, error) {
	key := kind + "\x00" + scope + "\x00" + fmt.Sprintf("%#v", args)
	if list, ok := cache.get(key); ok {
		return list.([]T), nil
	}
	list, err := load()
	if err != nil {
		return nil, err
	}
	cache.put(key, list, len(list))
	return list, nil
}

// Every read drops the lists that ran out, so a burst of searches does not hold its lists until the next one
func (c *searchCandidates) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, entry := range c.entries {
		if time.Since(entry.loaded) >= c.ttl {
			delete(c.entries, k)
		}
	}
	entry, ok := c.entries[key]
	return entry.list, ok
}

func (c *searchCandidates) put(key string, list any, rows int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttl <= 0 || rows > searchCandidateRows {
		return
	}
	if c.entries == nil {
		c.entries = map[string]searchCandidateList{}
	}
	delete(c.entries, key)
	total := rows
	for _, entry := range c.entries {
		total += entry.rows
	}
	for len(c.entries) >= searchCandidateMax || total > searchCandidateRows {
		oldest := ""
		for k, entry := range c.entries {
			if oldest == "" || entry.loaded.Before(c.entries[oldest].loaded) {
				oldest = k
			}
		}
		total -= c.entries[oldest].rows
		delete(c.entries, oldest)
	}
	c.entries[key] = searchCandidateList{loaded: time.Now(), rows: rows, list: list}
}
