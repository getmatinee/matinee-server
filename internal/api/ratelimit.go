// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Fixed-window in-memory rate limiting for credential-guessing endpoints

package api

import (
	"maps"
	"net/netip"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// One key per client, and an IPv6 client owns a whole /64 to pick its addresses from
func clientKey(c *gin.Context) string {
	addr, err := netip.ParseAddr(c.ClientIP())
	if err != nil {
		return c.ClientIP()
	}
	addr = addr.Unmap()
	if addr.Is6() {
		addr = netip.PrefixFrom(addr.WithZone(""), 64).Masked().Addr()
	}
	return addr.String()
}

// Keys are client addresses, user ids or file ids
type rateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	max     int
	buckets map[string]*rateBucket
	swept   time.Time
}

type rateBucket struct {
	count       int
	windowStart time.Time
}

func newRateLimiter(max int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		window:  window,
		max:     max,
		buckets: map[string]*rateBucket{},
	}
}

// Records an attempt for key and reports whether it is within the limit
func (r *rateLimiter) allow(key string) bool {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()

	if now.Sub(r.swept) >= r.window {
		r.swept = now
		maps.DeleteFunc(r.buckets, func(_ string, b *rateBucket) bool { return now.Sub(b.windowStart) >= r.window })
	}

	b, ok := r.buckets[key]
	if !ok || now.Sub(b.windowStart) >= r.window {
		r.buckets[key] = &rateBucket{count: 1, windowStart: now}
		return true
	}
	b.count++
	return b.count <= r.max
}

// Reports whether key used up its window, without counting the call as an attempt
func (r *rateLimiter) exhausted(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.buckets[key]
	return ok && time.Since(b.windowStart) < r.window && b.count >= r.max
}

func (r *rateLimiter) forget(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.buckets, key)
}

var (
	loginLimiter = newRateLimiter(10, time.Minute)
	totpLimiter  = newRateLimiter(5, time.Minute)
)

// Counts wrong passwords per account, since a guesser can spread its attempts over many addresses
var passwordFailures = newRateLimiter(10, 15*time.Minute)
