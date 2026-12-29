// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The position rules every writer of playlist and list entries shares

package database

import (
	"errors"
	"fmt"
	"slices"
)

var (
	ErrUnknownEntry  = errors.New("an entry is not part of the collection")
	ErrRepeatedEntry = errors.New("an entry is named twice")
)

// Reorders the named entries among the slots they already hold. Entries that are not named keep their place
func ReorderedPlaces(order, named []string) (places map[string]int, moved bool, err error) {
	places = make(map[string]int, len(order))
	for i, key := range order {
		places[key] = i
	}
	slots := make([]int, 0, len(named))
	seen := make(map[string]bool, len(named))
	for _, key := range named {
		place, known := places[key]
		if !known {
			return nil, false, ErrUnknownEntry
		}
		if seen[key] {
			return nil, false, ErrRepeatedEntry
		}
		seen[key] = true
		slots = append(slots, place)
	}
	sorted := slices.Sorted(slices.Values(slots))
	for i, key := range named {
		places[key] = sorted[i]
	}
	return places, !slices.Equal(slots, sorted), nil
}

// Tracks and ghost tracks share one position space, since a ghost is promoted to a track at its own position
func PlaylistAppendPositionSQL(argPos int) string {
	return fmt.Sprintf(`COALESCE((SELECT MAX(pos) + 1 FROM (
		SELECT position AS pos FROM playlist_tracks WHERE playlist_id = $%[1]d
		UNION ALL SELECT position FROM playlist_ghost_tracks WHERE playlist_id = $%[1]d
	) entries), 0)`, argPos)
}
