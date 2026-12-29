// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package diskspace reports the room left on the volume under a path and names the volume so paths on one disk can be told apart
package diskspace

type Usage struct {
	Volume string
	Free   uint64
	Total  uint64
}
