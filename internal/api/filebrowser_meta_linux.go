// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Linux file access of the admin file browser, birth time via statx, owner and group names and a rename that never replaces

//go:build linux

package api

import (
	"errors"
	"io/fs"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// NFS, tmpfs and old kernels answer false, and the field is then omitted from responses
func fileBirthTime(path string) (time.Time, bool) {
	var stx unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, path, unix.AT_STATX_DONT_SYNC|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stx)
	if err != nil || stx.Mask&unix.STATX_BTIME == 0 || stx.Btime.Sec == 0 {
		return time.Time{}, false
	}
	return time.Unix(stx.Btime.Sec, int64(stx.Btime.Nsec)), true
}

// Memoizes owner names for one listing, since media folders are typically single-owner
type ownerNameCache struct {
	users  map[uint32]string
	groups map[uint32]string
}

func (o *ownerNameCache) lookup(info fs.FileInfo) (string, string) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ""
	}
	if o.users == nil {
		o.users = map[uint32]string{}
		o.groups = map[uint32]string{}
	}
	owner, ok := o.users[st.Uid]
	if !ok {
		owner = strconv.FormatUint(uint64(st.Uid), 10)
		if u, err := user.LookupId(owner); err == nil {
			owner = u.Username
		}
		o.users[st.Uid] = owner
	}
	group, ok := o.groups[st.Gid]
	if !ok {
		group = strconv.FormatUint(uint64(st.Gid), 10)
		if g, err := user.LookupGroupId(group); err == nil {
			group = g.Name
		}
		o.groups[st.Gid] = group
	}
	return owner, group
}

// NFS and some FUSE mounts know no exclusive rename and answer EINVAL, so there the name is looked up first
func renameNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
		if _, statErr := os.Lstat(to); statErr == nil {
			return fs.ErrExist
		}
		return os.Rename(from, to)
	}
	return err
}
