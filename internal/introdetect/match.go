// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Pure fingerprint matcher for the longest common sub-fingerprint run between two episodes

package introdetect

import (
	"math/bits"
	"sort"
)

// Half-open point-index ranges into each array
type matchRun struct {
	startA, endA int
	startB, endB int
}

// Exact matches vote for time shifts, and the top shifts are scored with a hamming tolerance that bridges gaps up to maxGap points
func matchPair(a, b []uint32, hammingMax, maxGap, minVotes, minPoints int) (matchRun, bool) {
	if len(a) == 0 || len(b) == 0 {
		return matchRun{}, false
	}

	index := make(map[uint32][]int, len(a))
	for i, v := range a {
		index[v] = append(index[v], i)
	}
	votes := map[int]int{}
	for j, v := range b {
		for _, i := range index[v] {
			votes[i-j]++
		}
	}
	type candidate struct{ shift, votes int }
	var candidates []candidate
	for shift, count := range votes {
		if count >= minVotes {
			candidates = append(candidates, candidate{shift, count})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].votes != candidates[j].votes {
			return candidates[i].votes > candidates[j].votes
		}
		return candidates[i].shift < candidates[j].shift
	})
	if len(candidates) > 5 {
		candidates = candidates[:5]
	}

	best := matchRun{}
	bestLen := 0
	for _, c := range candidates {
		shift := c.shift
		lo := max(shift, 0)
		hi := min(len(b)+shift, len(a))

		runStart, lastMatch, gap := -1, -1, 0
		consider := func() {
			if runStart >= 0 && lastMatch+1-runStart > bestLen {
				bestLen = lastMatch + 1 - runStart
				best = matchRun{
					startA: runStart, endA: lastMatch + 1,
					startB: runStart - shift, endB: lastMatch + 1 - shift,
				}
			}
		}
		for i := lo; i < hi; i++ {
			if bits.OnesCount32(a[i]^b[i-shift]) <= hammingMax {
				if runStart < 0 {
					runStart = i
				}
				lastMatch = i
				gap = 0
			} else if runStart >= 0 {
				gap++
				if gap > maxGap {
					consider()
					runStart, lastMatch, gap = -1, -1, 0
				}
			}
		}
		consider()
	}

	if bestLen >= minPoints {
		return best, true
	}
	return matchRun{}, false
}
