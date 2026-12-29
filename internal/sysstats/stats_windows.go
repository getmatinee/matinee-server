// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Memory from GlobalMemoryStatusEx and processor times from GetSystemTimes

//go:build windows

package sysstats

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
)

// MEMORYSTATUSEX of the Windows API, whose first field has to hold the size of the structure
type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

func Memory() (MemoryStats, bool) {
	var status memoryStatusEx
	status.length = uint32(unsafe.Sizeof(status))
	if ok, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status))); ok == 0 || status.totalPhys == 0 {
		return MemoryStats{}, false
	}
	const mb = 1024 * 1024
	return MemoryStats{
		UsedMB:  int64((status.totalPhys - status.availPhys) / mb),
		TotalMB: int64(status.totalPhys / mb),
	}, true
}

// Kernel time includes the idle time, so the total is kernel plus user
func readCPUTimes() (idle, total uint64, ok bool) {
	var idleTime, kernelTime, userTime windows.Filetime
	if ok, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idleTime)), uintptr(unsafe.Pointer(&kernelTime)), uintptr(unsafe.Pointer(&userTime))); ok == 0 {
		return 0, 0, false
	}
	ticks := func(t windows.Filetime) uint64 { return uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime) }
	return ticks(idleTime), ticks(kernelTime) + ticks(userTime), true
}
