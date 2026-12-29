// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// File access of the admin file browser outside Linux, where responses omit birth time and owner names

//go:build !linux

package api

import (
	"io/fs"
	"os"
	"time"
)

func fileBirthTime(string) (time.Time, bool) {
	return time.Time{}, false
}

type ownerNameCache struct{}

func (ownerNameCache) lookup(fs.FileInfo) (string, string) {
	return "", ""
}

func renameNoReplace(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fs.ErrExist
	}
	return os.Rename(from, to)
}
