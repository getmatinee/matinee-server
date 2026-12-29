// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Process-wide memo for provider answers a library refresh would otherwise ask for once per album

package metadata

import "sync"

// Forgets every entry when its scope changes, such as another API key or language, or when it grows past memoMax
type memo[V any] struct {
	mu      sync.Mutex
	scope   string
	entries map[string]V
}

const memoMax = 4096

func (m *memo[V]) get(scope, key string) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scope != scope {
		var zero V
		return zero, false
	}
	value, ok := m.entries[key]
	return value, ok
}

func (m *memo[V]) put(scope, key string, value V) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scope != scope || m.entries == nil || len(m.entries) >= memoMax {
		m.scope = scope
		m.entries = map[string]V{}
	}
	m.entries[key] = value
}
