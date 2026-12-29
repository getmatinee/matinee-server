// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Query parameters that need shaping first, slices expanded into numbered placeholders that plan equally well on both engines and blank text stored as NULL

package database

import (
	"database/sql"
	"fmt"
	"strings"
)

// n must be at least 1, since an empty IN clause is not valid SQL
func In(start, n int) string {
	var b strings.Builder
	b.WriteByte('(')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "$%d", start+i)
	}
	b.WriteByte(')')
	return b.String()
}

func Expand[T any](args []any, values []T) []any {
	for _, v := range values {
		args = append(args, v)
	}
	return args
}

// Stores the trimmed text, or NULL when nothing is left of it
func NullIfBlank(value string) sql.NullString {
	value = strings.TrimSpace(value)
	return sql.NullString{String: value, Valid: value != ""}
}
