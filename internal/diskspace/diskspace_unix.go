// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Usage from statfs, with the volume told apart by its device number

//go:build unix

package diskspace

import (
	"strconv"

	"golang.org/x/sys/unix"
)

func Of(path string) (Usage, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return Usage{}, err
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return Usage{}, err
	}
	// The field types differ between systems, and FreeBSD reports a negative count once root's reserve is in use
	available := max(int64(fs.Bavail), 0)
	blockSize := uint64(fs.Bsize)
	return Usage{
		Volume: strconv.FormatUint(uint64(st.Dev), 10),
		Free:   uint64(available) * blockSize,
		Total:  uint64(fs.Blocks) * blockSize,
	}, nil
}
