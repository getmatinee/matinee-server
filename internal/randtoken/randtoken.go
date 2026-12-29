// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package randtoken mints the opaque secrets behind sessions, devices, sign-in tickets and email links
package randtoken

import (
	"crypto/rand"
	"encoding/base64"
)

// 256 random bits in URL-safe base64 behind the prefix
func New(prefix string) string {
	raw := make([]byte, 32)
	// crypto/rand never returns an error and crashes the process instead of handing out short randomness
	_, _ = rand.Read(raw)
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}
