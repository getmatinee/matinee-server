// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

//go:build unix

// Package procprio lowers the scheduling priority of spawned ffmpeg processes so batch work never competes with live playback
package procprio

import "syscall"

// Best effort, errors are ignored
func Lower(pid, nice int) {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice)
}
