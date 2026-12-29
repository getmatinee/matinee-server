// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// libx264 speed. A host that cannot sustain realtime at its preset buffers forever, so sessions walk the ladder down instead

package transcode

import "slices"

import "runtime"

// Fastest last, stopping at superfast because ultrafast drops CABAC, B-frames and deblocking, which blocks on fast motion
var softwarePresets = []string{"medium", "fast", "faster", "veryfast", "superfast"}

const defaultSoftwarePreset = "veryfast"

func ValidSoftwarePreset(preset string) bool {
	return slices.Contains(softwarePresets, preset)
}

// veryfast is the measured break-even at 1080p, and a host with few cores needs the headroom of superfast
func autoSoftwarePreset(numCPU int) string {
	if numCPU <= 4 {
		return softwarePresets[len(softwarePresets)-1]
	}
	return defaultSoftwarePreset
}

func stepPreset(base string, steps int) string {
	index := len(softwarePresets) - 1
	for i, p := range softwarePresets {
		if p == base {
			index = i
			break
		}
	}
	index += steps
	if index >= len(softwarePresets) {
		index = len(softwarePresets) - 1
	}
	if index < 0 {
		index = 0
	}
	return softwarePresets[index]
}

func atFastestPreset(preset string) bool {
	return preset == softwarePresets[len(softwarePresets)-1]
}

// One thread encodes 1080p veryfast below realtime, so the floor is two, and past four the returns fall off sharply
func liveEncodeThreads(numCPU, maxLiveWriters int) int {
	threads := min(max(numCPU/2, 2), 6)
	if maxLiveWriters > 0 && threads*maxLiveWriters > 2*numCPU {
		threads = max(2*numCPU/maxLiveWriters, 2)
	}
	return threads
}

// Only the software tonemap and scale graphs gain from more than one, a hardware graph only adds synchronisation
func filterThreads(useHW bool, threads int) int {
	if useHW {
		return 1
	}
	if threads > 4 {
		return 4
	}
	return threads
}

func defaultThreadsForHost(maxLiveWriters int) int {
	return liveEncodeThreads(runtime.NumCPU(), maxLiveWriters)
}
