// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the crypto helpers the host hands to plugins

package plugins

import (
	"regexp"
	"testing"
)

// RFC 7636 appendix B gives this verifier and challenge, so a plugin's PKCE request is right when this is
func TestPKCEChallengeMatchesTheRFCExample(t *testing.T) {
	inst := loadTestPlugin(t, `
		var c = matinee.crypto.sha256('dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk', 'base64url')
		if (c !== 'E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM') throw new Error('challenge ' + c)
		if (matinee.crypto.sha256('abc') !== 'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad') throw new Error('hex digest')
		if (matinee.crypto.base64('client:secret') !== 'Y2xpZW50OnNlY3JldA==') throw new Error('std base64')
		if (matinee.crypto.base64('Zoë', 'url') !== 'Wm_Dqw') throw new Error('url base64')
		if (matinee.crypto.base64Decode('eyJuYW1lIjoiWm_DqyJ9') !== '{"name":"Zoë"}') throw new Error('decode')
	`)
	_ = inst
}

func TestRandomTokensAreURLSafeAndDistinct(t *testing.T) {
	seen := map[string]bool{}
	urlSafe := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for range 100 {
		token, err := cryptoRandomToken(0)
		if err != nil {
			t.Fatal(err)
		}
		if len(token) != 43 || !urlSafe.MatchString(token) || seen[token] {
			t.Fatalf("token %q is not a fresh 43 character base64url value", token)
		}
		seen[token] = true
	}
	for _, n := range []int{-1, cryptoTokenMaxBytes + 1} {
		if _, err := cryptoRandomToken(n); err == nil {
			t.Errorf("randomToken(%d) was accepted", n)
		}
	}
	if _, err := cryptoSHA256("x", "base32"); err == nil {
		t.Error("an unknown digest encoding was accepted")
	}
}
