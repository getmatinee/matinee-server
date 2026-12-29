// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package mediapath resolves the catalog and library paths shared by scanning and the API
package mediapath

import (
	"path/filepath"
	"strings"
)

// Checks lexical containment. Library scans may follow symlinks inside configured roots
func Within(base, target string) bool {
	if base == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Leading slashes from the folder picker are relative to the media root unless the path already includes that root
func Resolve(base, path string) string {
	if path == "" {
		return ""
	}
	base, path = filepath.Clean(base), filepath.Clean(path)
	// Paths on another Windows drive have no relative form and are stored whole
	if Within(base, path) || filepath.VolumeName(path) != "" {
		return path
	}
	return filepath.Join(base, strings.TrimLeft(path, string(filepath.Separator)))
}

// Sibling library roots are stored with a relative parent component and checked against configured roots at access time
func Relative(base, path string) string {
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(path)); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(filepath.Clean(path))
}
