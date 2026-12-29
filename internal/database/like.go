// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// LIKE patterns over stored file paths. Wildcard characters in a folder name are escaped, so it always matches literally

package database

import "strings"

func PathPrefixPattern(dirRel string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSuffix(dirRel, "/"))
	return escaped + "/%"
}
