// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The eviction order every cache in this package prunes by, while each cache walks its own layout

package transcode

import (
	"sort"
	"time"
)

// keep marks a file a live session is still serving, which only the HLS cache has
type prunable struct {
	path    string
	size    int64
	modTime time.Time
	keep    bool
}

// Returns what is left. Kept files go last and only once the total still exceeds maxBytes+slack
func pruneOldest(items []prunable, total, maxBytes, slack int64, remove func(string) error) int64 {
	if total <= maxBytes {
		return total
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].keep != items[j].keep {
			return !items[i].keep
		}
		return items[i].modTime.Before(items[j].modTime)
	})
	for _, item := range items {
		if total <= maxBytes {
			break
		}
		if item.keep && total <= maxBytes+slack {
			break
		}
		if err := remove(item.path); err == nil {
			total -= item.size
		}
	}
	return total
}
