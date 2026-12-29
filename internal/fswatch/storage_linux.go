// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tells file systems that only see changes made through this host apart by their statfs magic

//go:build linux

package fswatch

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Every FUSE mount polls, local ones such as mergerfs included, because statfs reports them all alike
var pollMagics = map[uint32]string{
	0x6969:     "NFS",
	0x517b:     "SMB",
	0xfe534d42: "SMB",
	0xff534d42: "CIFS",
	0x65735546: "FUSE",
	0x01021997: "9P",
	0x00c36400: "Ceph",
	0x0bd00bd0: "Lustre",
	0x5346414f: "AFS",
	0x6b414653: "AFS",
	0x47504653: "GPFS",
	0x19830326: "BeeGFS",
	0x01161970: "GFS2",
	0x7461636f: "OCFS2",
	0x73757245: "Coda",
	0x564c:     "NCP",
	0x786f4256: "vboxsf",
	0x0187:     "autofs",
}

// The magic is int32 on 386 and arm, where CIFS reads negative, so it is compared as uint32
func magicName(magic uint32) (string, bool) {
	name, ok := pollMagics[magic]
	return name, ok
}

func networkFS(path string) string {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return ""
	}
	name, _ := magicName(uint32(st.Type))
	return name
}

func deviceOf(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}

// The user namespace limit is what a rootless container really gets, so the smaller of the two counts
func systemWatchLimit() int {
	limit := 0
	for _, path := range []string{"/proc/sys/fs/inotify/max_user_watches", "/proc/sys/user/max_inotify_watches"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || n <= 0 {
			continue
		}
		if limit == 0 || n < limit {
			limit = n
		}
	}
	return limit
}
