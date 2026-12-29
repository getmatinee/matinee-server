// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Fixtures must isolate global state as well as library and account rows

package dbtest

import "testing"

func TestConnectionsHaveIndependentSettings(t *testing.T) {
	first := Open(t)
	second := Open(t)
	if _, err := first.Exec(`INSERT INTO app_settings (key, value) VALUES ('fixture-isolation', '{}')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := second.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = 'fixture-isolation'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("another fixture can read the first fixture's settings")
	}
}
