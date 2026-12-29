// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tokens travel in URLs and headers, so they must be URL-safe and never repeat

package randtoken

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestTokensAreURLSafeAndCarry256Bits(t *testing.T) {
	seen := map[string]bool{}
	for range 64 {
		token := New("mtk_")
		body, ok := strings.CutPrefix(token, "mtk_")
		if !ok {
			t.Fatalf("%q lost its prefix", token)
		}
		raw, err := base64.RawURLEncoding.DecodeString(body)
		if err != nil || len(raw) != 32 {
			t.Fatalf("%q is not 32 bytes of URL-safe base64: %v", token, err)
		}
		if seen[token] {
			t.Fatalf("%q was minted twice", token)
		}
		seen[token] = true
	}
}
