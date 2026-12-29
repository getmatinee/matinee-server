// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The kernel notification backend every platform file implements

package fswatch

import "errors"

type changeOp int

const (
	opCreated changeOp = iota
	opWritten
	opRemoved
	opRenamed
)

type change struct {
	path string
	op   changeOp
}

// Recursive backends watch a root with one handle, the others need one watch per folder
type notifier interface {
	recursive() bool
	add(dir string) error
	remove(dir string)
	close() error
}

var errUnsupported = errors.New("this system cannot report file changes")
