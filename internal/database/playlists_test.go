// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the manual order of list and playlist entries

package database

import (
	"errors"
	"sort"
	"strings"
	"testing"
)

func orderOf(places map[string]int) string {
	keys := make([]string, 0, len(places))
	for key := range places {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return places[keys[i]] < places[keys[j]] })
	return strings.Join(keys, "")
}

func TestNamedEntriesTradePlacesAmongThemselves(t *testing.T) {
	order := strings.Split("abcdef", "")
	cases := []struct {
		name  string
		named string
		want  string
		moved bool
		err   error
	}{
		{"every entry in a new order", "fedcba", "fedcba", true, nil},
		{"one entry moved to the front", "cabdef", "cabdef", true, nil},
		{"the entries the caller cannot see keep their places", "eca", "ebcdaf", true, nil},
		{"two neighbours swapped", "dc", "abdcef", true, nil},
		{"the order they already stand in", "bdf", "abcdef", false, nil},
		{"one entry alone cannot move", "d", "abcdef", false, nil},
		{"nothing named", "", "abcdef", false, nil},
		{"an entry the collection does not hold", "abz", "", false, ErrUnknownEntry},
		{"an entry named twice", "aba", "", false, ErrRepeatedEntry},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var named []string
			if c.named != "" {
				named = strings.Split(c.named, "")
			}
			places, moved, err := ReorderedPlaces(order, named)
			if !errors.Is(err, c.err) {
				t.Fatalf("error = %v, want %v", err, c.err)
			}
			if c.err != nil {
				return
			}
			if got := orderOf(places); got != c.want || moved != c.moved {
				t.Errorf("order = %s moved %v, want %s moved %v", got, moved, c.want, c.moved)
			}
			for i, key := range strings.Split(orderOf(places), "") {
				if places[key] != i {
					t.Errorf("place of %s is %d, want places without gaps", key, places[key])
				}
			}
		})
	}
}
