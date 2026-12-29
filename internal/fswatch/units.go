// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Maps a changed path to the top-level folder of its root, the unit a partial scan covers

package fswatch

import (
	"path/filepath"
	"strings"
)

// Files directly in root have no folder, which asks for the whole library
func unitOf(root, path string, isDir bool) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
	if len(parts) == 1 && !isDir {
		return "", true
	}
	return filepath.Join(root, parts[0]), true
}
