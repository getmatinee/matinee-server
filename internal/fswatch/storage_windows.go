// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Windows reports changes on local disks and SMB shares alike, so no root polls for its file system

//go:build windows

package fswatch

func networkFS(string) string { return "" }

func deviceOf(string) (uint64, error) { return 0, nil }

func systemWatchLimit() int { return 0 }
