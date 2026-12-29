// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package settingsval reads stored settings for the API and the scanner
package settingsval

import "encoding/json"

// Nil means the setting was never written and the caller's default stands
func BoolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// Absent and unreadable blobs both give an empty map, so a caller can index the result either way
func JSONMap(data []byte) map[string]any {
	if len(data) == 0 {
		return map[string]any{}
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return map[string]any{}
	}
	return result
}
