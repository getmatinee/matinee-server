// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// What one scan did to its library, counted while it runs and stored with the job

package scanner

import (
	"context"
	"encoding/json"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Files in gone went missing during this scan. One that another file replaced counts as replaced only
type scanTally struct {
	added      int
	replaced   int
	removed    int
	failed     int
	problems   models.FileProblemCounts
	unnumbered []string
	gone       map[uuid.UUID]struct{}
	old        map[uuid.UUID]struct{}
}

// Files without an episode number get no row in the catalog, so the job is what remembers them
type storedScanResult struct {
	models.ScanResult
	UnnumberedFiles []string `json:"unnumbered_files,omitempty"`
}

// Outside a scan job the tally is not reported
func scanTallyOf(ctx context.Context) *scanTally {
	if cache, ok := ctx.Value(scanDiscoveryKey{}).(*scanDiscovery); ok && cache.tally != nil {
		return cache.tally
	}
	return &scanTally{}
}

func (t *scanTally) lost(ids []uuid.UUID) {
	if t.gone == nil {
		t.gone = map[uuid.UUID]struct{}{}
	}
	for _, id := range ids {
		if _, replaced := t.old[id]; !replaced {
			t.gone[id] = struct{}{}
		}
	}
}

// One new file and one lost file are a single replacement
func (t *scanTally) replacedBy(old uuid.UUID, countedAsNew bool) {
	if t.old == nil {
		t.old = map[uuid.UUID]struct{}{}
	}
	t.old[old] = struct{}{}
	delete(t.gone, old)
	t.replaced++
	if countedAsNew && t.added > 0 {
		t.added--
	}
}

// Files that were read before and changed on disk were overwritten by another version. Damage an earlier scan found is not news
func (t *scanTally) known(kf knownMediaFile, left bool, err error) {
	switch {
	case err != nil:
		t.failed++
	case !left && kf.probed:
		t.replaced++
	}
}

func (t *scanTally) result() models.ScanResult {
	return models.ScanResult{Added: t.added, Replaced: t.replaced, Removed: t.removed + len(t.gone), Failed: t.failed, Problems: t.problems}
}

func (t *scanTally) encoded() any {
	if t == nil {
		return nil
	}
	body, err := json.Marshal(storedScanResult{t.result(), t.unnumbered})
	if err != nil {
		return nil
	}
	return string(body)
}
