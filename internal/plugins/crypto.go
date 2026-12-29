// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Hashing, encoding and randomness for sign-in plugins doing OAuth state and PKCE, backed by the Go standard library

package plugins

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

const cryptoTokenMaxBytes = 256

func (i *Instance) installCryptoAPI(host *goja.Object) {
	obj := i.vm.NewObject()
	_ = obj.Set("randomToken", cryptoRandomToken)
	_ = obj.Set("sha256", cryptoSHA256)
	_ = obj.Set("base64", cryptoBase64)
	_ = obj.Set("base64Decode", cryptoBase64Decode)
	_ = host.Set("crypto", obj)
}

// Unpadded base64url text of n random bytes, 32 when n is zero. PKCE verifiers and state values use it as is
func cryptoRandomToken(n int) (string, error) {
	if n == 0 {
		n = 32
	}
	if n < 1 || n > cryptoTokenMaxBytes {
		return "", fmt.Errorf("crypto.randomToken: between 1 and %d bytes", cryptoTokenMaxBytes)
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// The digest of the text's UTF-8 bytes as hex, or as unpadded base64url, the form a PKCE S256 challenge takes
func cryptoSHA256(text, encoding string) (string, error) {
	sum := sha256.Sum256([]byte(text))
	switch encoding {
	case "", "hex":
		return hex.EncodeToString(sum[:]), nil
	case "base64url":
		return base64.RawURLEncoding.EncodeToString(sum[:]), nil
	}
	return "", fmt.Errorf("crypto.sha256: encoding %q is neither hex nor base64url", encoding)
}

// Padded standard base64 by default, the form an HTTP Basic header takes, or unpadded base64url
func cryptoBase64(text, variant string) (string, error) {
	switch variant {
	case "", "std":
		return base64.StdEncoding.EncodeToString([]byte(text)), nil
	case "url":
		return base64.RawURLEncoding.EncodeToString([]byte(text)), nil
	}
	return "", fmt.Errorf("crypto.base64: variant %q is neither std nor url", variant)
}

// Reads either alphabet with or without padding, which covers the payload segment of a JWT
func cryptoBase64Decode(text string) (string, error) {
	clean := strings.TrimRight(strings.TrimSpace(text), "=")
	clean = strings.NewReplacer("+", "-", "/", "_").Replace(clean)
	out, err := base64.RawURLEncoding.DecodeString(clean)
	if err != nil {
		return "", fmt.Errorf("crypto.base64Decode: %w", err)
	}
	return string(out), nil
}
