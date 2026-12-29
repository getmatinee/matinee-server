// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package workgroup tracks admitted background work and bounds shutdown waits
package workgroup

import (
	"context"
	"sync"
)

// Unlike a WaitGroup it refuses new work once closed, so a request may still arrive while shutdown waits
type Gate struct {
	mu     sync.Mutex
	count  int
	closed bool
	idle   chan struct{}
}

// False once the gate is closed, and then the caller must neither start the work nor call Leave
func (g *Gate) Enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	if g.count == 0 {
		g.idle = make(chan struct{})
	}
	g.count++
	return true
}

func (g *Gate) Leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.count--
	if g.count == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// Reports whether the work drained before ctx was done
func (g *Gate) Wait(ctx context.Context) bool {
	g.mu.Lock()
	if g.count == 0 {
		g.mu.Unlock()
		return true
	}
	// This busy period's channel still closes when a later Enter has already opened the next one
	idle := g.idle
	g.mu.Unlock()
	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

func (g *Gate) CloseAndWait(ctx context.Context) bool {
	g.Close()
	return g.Wait(ctx)
}

func (g *Gate) Close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// Admits work again for a gate that outlives the owner that closed it. Work still in flight keeps its count
func (g *Gate) Open() {
	g.mu.Lock()
	g.closed = false
	g.mu.Unlock()
}
