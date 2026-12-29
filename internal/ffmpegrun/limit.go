// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Bounded functional output stops the producer instead of accepting a truncated result

package ffmpegrun

import (
	"bytes"
	"context"
	"errors"
)

var ErrOutputLimit = errors.New("command output exceeds capture limit")

// One command pipe owns the buffer. Inspect the result only after the command has exited
type LimitedBuffer struct {
	Limit    int
	Cancel   context.CancelFunc
	data     bytes.Buffer
	exceeded bool
}

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	if b.exceeded || len(p) > b.Limit-b.data.Len() {
		b.exceeded = true
		if b.Cancel != nil {
			b.Cancel()
		}
		return 0, ErrOutputLimit
	}
	return b.data.Write(p)
}

func (b *LimitedBuffer) Err() error {
	if b.exceeded {
		return ErrOutputLimit
	}
	return nil
}

func (b *LimitedBuffer) Bytes() []byte  { return b.data.Bytes() }
func (b *LimitedBuffer) String() string { return b.data.String() }
