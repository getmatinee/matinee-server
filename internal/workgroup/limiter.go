// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Render capacity changes retain running jobs and wake queued work when space becomes available

package workgroup

import (
	"context"
	"slices"
	"sync"
)

func NewLimiter(limit int) *Limiter {
	return &Limiter{limit: limit}
}

type Limiter struct {
	mu      sync.Mutex
	limit   int
	active  int
	waiters []chan struct{}
}

func (l *Limiter) SetLimit(limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
	l.grantLocked()
}

func (l *Limiter) Acquire(ctx context.Context) error {
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return err
	}
	ready := make(chan struct{})
	l.waiters = append(l.waiters, ready)
	l.grantLocked()
	l.mu.Unlock()
	select {
	case <-ready:
		if err := ctx.Err(); err != nil {
			l.Release()
			return err
		}
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		if i := slices.Index(l.waiters, ready); i >= 0 {
			l.waiters = slices.Delete(l.waiters, i, i+1)
		} else {
			l.active--
		}
		l.grantLocked()
		l.mu.Unlock()
		return ctx.Err()
	}
}

func (l *Limiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	l.grantLocked()
}

func (l *Limiter) grantLocked() {
	for l.active < l.limit && len(l.waiters) > 0 {
		ready := l.waiters[0]
		l.waiters = slices.Delete(l.waiters, 0, 1)
		l.active++
		close(ready)
	}
}
