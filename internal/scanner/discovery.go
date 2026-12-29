// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One scan reuses its directory inventory for relocation and sequential discovery

package scanner

import (
	"context"
	"fmt"
	"os"
	"time"
)

type scanDiscoveryKey struct{}
type discoveredFile struct {
	path string
	info os.FileInfo
}
type scanDiscovery struct {
	dirs       map[string][]os.DirEntry
	walks      map[string][]discoveredFile
	report     progressReporter
	lastReport time.Time
	scope      *scanScope
	tally      *scanTally
}

func endDiscovery(ctx context.Context) {
	if cache, ok := ctx.Value(scanDiscoveryKey{}).(*scanDiscovery); ok {
		cache.report = nil
	}
}

func scanReadDir(ctx context.Context, path string) ([]os.DirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache, _ := ctx.Value(scanDiscoveryKey{}).(*scanDiscovery)
	if cache != nil {
		if entries, ok := cache.dirs[path]; ok {
			return entries, nil
		}
		if cache.report != nil && time.Since(cache.lastReport) >= time.Second {
			cache.lastReport = time.Now()
			cache.report(0, fmt.Sprintf("Discovering media (%d folders): %s", len(cache.dirs), path))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err == nil && cache != nil {
		cache.dirs[path] = entries
	}
	return entries, err
}
