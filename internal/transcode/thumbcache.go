// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Keeps the artwork variant cache from growing without end

package transcode

import (
	"os"
	"path/filepath"
	"strings"
)

// Variants are keyed by source mtime, so every refresh strands the previous ones, which are cheap to redo
const ThumbCacheMaxBytes int64 = 4 << 30

// The directory /api/assets renders its variants into
func thumbDir(metadataCachePath string) string {
	return filepath.Join(metadataCachePath, "thumbs")
}

func PruneThumbCache(metadataCachePath string, maxBytes int64) {
	if maxBytes <= 0 || strings.TrimSpace(metadataCachePath) == "" {
		return
	}
	dir := thumbDir(metadataCachePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var files []prunable
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		// .tmp is a render in flight or a killed one, so it counts but is never offered for deletion
		total += info.Size()
		if strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		files = append(files, prunable{
			path:    filepath.Join(dir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	pruneOldest(files, total, maxBytes, 0, os.Remove)
}
