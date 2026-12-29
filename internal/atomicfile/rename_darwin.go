// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Publishes a regular file on macOS without replacing one that is already there

package atomicfile

import (
	"os"

	"golang.org/x/sys/unix"
)

func renameNoReplace(source, target string) error {
	if err := unix.RenamexNp(source, target, unix.RENAME_EXCL); err != nil {
		return &os.LinkError{Op: "rename", Old: source, New: target, Err: err}
	}
	return nil
}
