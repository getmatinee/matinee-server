// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoveryReportsItsDirectoryAndStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "unavailable")
	var message string
	cache := &scanDiscovery{dirs: map[string][]os.DirEntry{}, report: func(_ int, detail string) {
		message = detail
		cancel()
	}}
	ctx = context.WithValue(ctx, scanDiscoveryKey{}, cache)
	if _, err := scanReadDir(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("directory read after cancellation = %v", err)
	}
	if !strings.Contains(message, path) || !strings.Contains(message, "Discovering") {
		t.Fatalf("discovery progress = %q", message)
	}
}
