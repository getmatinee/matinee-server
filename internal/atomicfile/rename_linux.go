// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Publishes a regular file on Linux without replacing one that is already there

package atomicfile

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// NFS and FUSE refuse every rename flag with EINVAL, and a hard link is just as exclusive for a regular file
func renameNoReplace(source, target string) error {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		if err := os.Link(source, target); err != nil {
			return err
		}
		return os.Remove(source)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: source, New: target, Err: err}
	}
	return nil
}
