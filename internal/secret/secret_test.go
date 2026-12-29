// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

package secret

import (
	"encoding/base64"
	"testing"
)

func TestSealedValuesOpenOnlyUnderTheirPassphrase(t *testing.T) {
	sealed, err := Seal("tmdb-key", "passphrase-one")
	if err != nil {
		t.Fatal(err)
	}
	if sealed == "tmdb-key" {
		t.Fatal("sealed value equals the plaintext")
	}
	if plain, err := Open(sealed, "passphrase-one"); err != nil || plain != "tmdb-key" {
		t.Fatalf("Open = %q, %v", plain, err)
	}
	if _, err := Open(sealed, "passphrase-two"); err == nil {
		t.Fatal("another passphrase opened the value")
	}
}

func TestSealingTwiceGivesDifferentCiphertexts(t *testing.T) {
	a, _ := Seal("same", "passphrase")
	b, _ := Seal("same", "passphrase")
	if a == b {
		t.Fatal("two seals of one value are identical, so the nonce is not random")
	}
}

func TestTamperedCiphertextDoesNotOpen(t *testing.T) {
	sealed, _ := Seal("value", "passphrase")
	raw, _ := base64.StdEncoding.DecodeString(sealed)
	raw[len(raw)-1] ^= 1
	if _, err := Open(base64.StdEncoding.EncodeToString(raw), "passphrase"); err == nil {
		t.Fatal("a flipped bit still opened")
	}
}

func TestEmptyStaysEmpty(t *testing.T) {
	if sealed, err := Seal("", "passphrase"); err != nil || sealed != "" {
		t.Fatalf("Seal(\"\") = %q, %v", sealed, err)
	}
	if plain, err := Open("", "passphrase"); err != nil || plain != "" {
		t.Fatalf("Open(\"\") = %q, %v", plain, err)
	}
}

// Stored SMTP passwords, TOTP secrets and provider keys were sealed this way, so this vector must keep opening
func TestStoredValuesKeepOpening(t *testing.T) {
	const stored = "5JyC4cKK7VeRHbrE0W6F9ok4fT0sIhnuQN6H5X0juzgnR0Gfcp7DbrA="
	if plain, err := Open(stored, "a-jwt-secret-of-at-least-32-bytes!!"); err != nil || plain != "smtp-password" {
		t.Fatalf("Open = %q, %v", plain, err)
	}
}
