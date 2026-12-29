// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The folders below a library root that a scan enters, following linked folders once

package fswatch

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
)

// Stops at the first folder on a network file system and names it, since one such folder makes the whole root a polled one
func walkFolders(ctx context.Context, root Root) ([]string, string) {
	visited := map[string]bool{}
	var folders []string
	network := ""
	rootDev, _ := deviceOf(root.Path)
	var walk func(dir string, dev uint64)
	walk = func(dir string, dev uint64) {
		if ctx.Err() != nil || network != "" {
			return
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil || visited[resolved] {
			return
		}
		visited[resolved] = true
		if d, err := deviceOf(dir); err == nil && d != dev {
			if name := networkFS(dir); name != "" {
				network = name
				return
			}
			dev = d
		}
		folders = append(folders, dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if isDirEntry(dir, entry) && !prunedDir(root.LibraryType, entry.Name()) {
				walk(filepath.Join(dir, entry.Name()), dev)
			}
		}
	}
	walk(root.Path, rootDev)
	return folders, network
}

// Directory listings report a linked folder as a plain symlink, so the link is followed
func isDirEntry(dir string, entry fs.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&fs.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, entry.Name()))
	return err == nil && info.IsDir()
}
