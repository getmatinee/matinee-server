// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Usage from GetDiskFreeSpaceEx, with the volume told apart by its mount path

//go:build windows

package diskspace

import (
	"golang.org/x/sys/windows"
)

func Of(path string) (Usage, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return Usage{}, err
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &available, &total, &free); err != nil {
		return Usage{}, err
	}
	volume := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(name, &volume[0], uint32(len(volume))); err != nil {
		return Usage{}, err
	}
	return Usage{Volume: windows.UTF16ToString(volume), Free: available, Total: total}, nil
}
