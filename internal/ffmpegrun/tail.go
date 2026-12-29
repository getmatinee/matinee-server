// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Bounded diagnostic output for commands that may run for hours

package ffmpegrun

import "bytes"

const diagnosticBytes = 8192

// Read the tail only after the command has exited. Stop runs once, when StopOn shows up
type TailBuffer struct {
	StopOn  string
	Stop    func()
	data    [diagnosticBytes]byte
	size    int
	stopped bool
}

func (b *TailBuffer) Write(p []byte) (int, error) {
	if b.stopped {
		return len(p), nil
	}
	n := b.keep(p)
	if b.StopOn != "" && b.Stop != nil && bytes.Contains(b.data[:b.size], []byte(b.StopOn)) {
		b.stopped = true
		b.Stop()
	}
	return n, nil
}

func (b *TailBuffer) keep(p []byte) int {
	n := len(p)
	if n >= len(b.data) {
		b.size = copy(b.data[:], p[n-len(b.data):])
		return n
	}
	if overflow := b.size + n - len(b.data); overflow > 0 {
		b.size = copy(b.data[:], b.data[overflow:b.size])
	}
	b.size += copy(b.data[b.size:], p)
	return n
}

func (b *TailBuffer) String() string { return string(b.data[:b.size]) }
