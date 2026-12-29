// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The library grant check every listing, matcher and plugin search shares

package database

import "fmt"

// Holds only with an explicit library_permissions row. Admins bypass in code, and the caller binds its user id at argPos
func LibraryGrantSQL(libraryColumn string, argPos int) string {
	return fmt.Sprintf(`(EXISTS (SELECT 1 FROM library_permissions acp WHERE acp.library_id = %s AND acp.user_id = $%d))`,
		libraryColumn, argPos)
}
