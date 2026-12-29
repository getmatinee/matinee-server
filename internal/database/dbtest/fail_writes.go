// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Database fault injection for transaction rollback tests on both backends

package dbtest

import (
	"database/sql"
	"regexp"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database"
)

// Rejects writes until the returned function runs or the test ends
func FailWrites(t *testing.T, db *sql.DB, table, operation string) func() {
	t.Helper()
	if !regexp.MustCompile(`^[a-z_]+$`).MatchString(table) || (operation != "INSERT" && operation != "UPDATE" && operation != "DELETE") {
		t.Fatal("invalid fault injection target")
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("fault injection: %v", err)
		}
	}
	name := "reject_" + table + "_write"
	drop := `DROP TRIGGER IF EXISTS ` + name
	if database.SQLDialect().Name() == string(database.BackendPostgres) {
		exec(`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected write failure'; END $$`)
		exec(`CREATE TRIGGER ` + name + ` BEFORE ` + operation + ` ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION ` + name + `()`)
		drop += ` ON ` + table
	} else {
		exec(`CREATE TRIGGER ` + name + ` BEFORE ` + operation + ` ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'injected write failure'); END`)
	}
	removed := false
	remove := func() {
		if removed {
			return
		}
		exec(drop)
		if database.SQLDialect().Name() == string(database.BackendPostgres) {
			exec(`DROP FUNCTION ` + name + `()`)
		}
		removed = true
	}
	t.Cleanup(remove)
	return remove
}
