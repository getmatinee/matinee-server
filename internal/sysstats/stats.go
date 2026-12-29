// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package sysstats samples host memory and CPU usage for the admin dashboard, from /proc or from the Windows kernel
package sysstats

import (
	"sync"
	"time"
)

type MemoryStats struct {
	UsedMB  int64
	TotalMB int64
}

var (
	cpuMu         sync.Mutex
	lastCPUIdle   uint64
	lastCPUTotal  uint64
	lastCPUSample time.Time
)

// The share of the time since the last call that the processors were busy, so the first call answers zero
func CPUPercent() (float64, bool) {
	idle, total, ok := readCPUTimes()
	if !ok {
		return 0, false
	}

	cpuMu.Lock()
	defer cpuMu.Unlock()

	if lastCPUSample.IsZero() {
		lastCPUIdle = idle
		lastCPUTotal = total
		lastCPUSample = time.Now()
		return 0, true
	}

	idleDelta := idle - lastCPUIdle
	totalDelta := total - lastCPUTotal
	lastCPUIdle = idle
	lastCPUTotal = total
	lastCPUSample = time.Now()

	return busyPercent(idleDelta, totalDelta), true
}

func busyPercent(idleDelta, totalDelta uint64) float64 {
	if totalDelta == 0 {
		return 0
	}
	used := (float64(totalDelta) - float64(idleDelta)) / float64(totalDelta) * 100
	return min(max(used, 0), 100)
}
