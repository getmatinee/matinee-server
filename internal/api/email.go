// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The one rule for what counts as an email address, shared by setup, self-registration and the account editors

package api

import (
	"net/mail"
	"strings"
)

// Lenient for addresses like admin@localhost, but a display name is refused since only the bare address is stored
func normalizeEmail(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || parsed.Address != trimmed {
		return "", false
	}
	return trimmed, true
}
