// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Memory from /proc/meminfo and processor times from /proc/stat, which only Linux fills

//go:build !windows

package sysstats

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

func Memory() (MemoryStats, bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return MemoryStats{}, false
	}
	defer f.Close()

	var totalKB, availableKB int64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			totalKB = parseKB(line)
		} else if strings.HasPrefix(line, "MemAvailable:") {
			availableKB = parseKB(line)
		}
	}
	if err := scanner.Err(); err != nil {
		return MemoryStats{}, false
	}
	if totalKB <= 0 {
		return MemoryStats{}, false
	}
	if availableKB <= 0 {
		availableKB = totalKB
	}
	usedKB := totalKB - availableKB
	return MemoryStats{
		UsedMB:  usedKB / 1024,
		TotalMB: totalKB / 1024,
	}, true
}

func readCPUTimes() (idle, total uint64, ok bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	if !strings.HasPrefix(line, "cpu ") {
		return 0, 0, false
	}
	fields := strings.Fields(line)[1:]
	if len(fields) < 4 {
		return 0, 0, false
	}
	var sum uint64
	for _, f := range fields {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		sum += v
	}
	idleVal, err := strconv.ParseUint(fields[3], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return idleVal, sum, true
}

func parseKB(line string) int64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	v, _ := strconv.ParseInt(fields[1], 10, 64)
	return v
}
