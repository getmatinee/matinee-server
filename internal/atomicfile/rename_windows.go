// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Publishes a regular file on Windows without replacing one that is already there

package atomicfile

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// MoveFileEx without the replace flag refuses an existing target, which is the whole guarantee
func renameNoReplace(source, target string) error {
	var paths [2]*uint16
	for index, path := range []string{source, target} {
		full, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(full, `\\?\`) {
			if strings.HasPrefix(full, `\\`) {
				full = `\\?\UNC\` + full[2:]
			} else {
				full = `\\?\` + full
			}
		}
		paths[index], err = windows.UTF16PtrFromString(full)
		if err != nil {
			return err
		}
	}
	if err := windows.MoveFileEx(paths[0], paths[1], windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: source, New: target, Err: err}
	}
	return nil
}
