// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Platforms without a supported change backend poll every root

//go:build !linux && !windows

package fswatch

import (
	"context"
	"sync"
)

func newNotifier(context.Context, *sync.WaitGroup, func(change), func(string), func(string, error)) (notifier, error) {
	return nil, errUnsupported
}

func limitReason(error) (string, bool) { return ReasonNotifyFailed, false }

func stillWriting(string) bool { return false }

func networkFS(string) string { return "" }

func deviceOf(string) (uint64, error) { return 0, nil }

func systemWatchLimit() int { return 0 }
