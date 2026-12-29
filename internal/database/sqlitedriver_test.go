// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Covers the driver methods database/sql never reaches, since nothing else would notice if they broke

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"testing"
)

// Driver-level handle, the only way to reach these methods
func openDriverConn(t *testing.T) driver.Conn {
	t.Helper()
	dsn := sqliteDSN(filepath.Join(t.TempDir(), "driver.db"))
	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		t.Fatalf("open the pool: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Driver().Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestDeprecatedDriverMethodsMatchTheirContextTwins(t *testing.T) {
	conn := openDriverConn(t)

	//nolint:staticcheck // calling the deprecated method is the point of this test
	tx, err := conn.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if tx == nil {
		t.Fatal("Begin returned no transaction")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	// The statements below are written in the Postgres form the rest of the codebase uses
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		t.Fatal("the connection does not implement driver.ExecerContext")
	}
	if _, err := execer.ExecContext(context.Background(),
		`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT)`, nil); err != nil {
		t.Fatalf("create: %v", err)
	}

	insert, err := conn.Prepare(`INSERT INTO t (id, name) VALUES ($1, $2)`)
	if err != nil {
		t.Fatalf("prepare insert: %v", err)
	}
	defer func() { _ = insert.Close() }()
	//nolint:staticcheck // calling the deprecated method is the point of this test
	if _, err := insert.Exec([]driver.Value{int64(1), "one"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	query, err := conn.Prepare(`SELECT name FROM t WHERE id = $1`)
	if err != nil {
		t.Fatalf("prepare select: %v", err)
	}
	defer func() { _ = query.Close() }()
	//nolint:staticcheck // calling the deprecated method is the point of this test
	rows, err := query.Query([]driver.Value{int64(1)})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		t.Fatalf("read the inserted row: %v", err)
	}
	if got, ok := values[0].(string); !ok || got != "one" {
		t.Errorf("the row Exec wrote reads back as %v, want \"one\"", values[0])
	}
}

func TestNamedValuesNumberFromOne(t *testing.T) {
	named := namedValues([]driver.Value{"a", int64(2)})
	if len(named) != 2 {
		t.Fatalf("got %d named values, want 2", len(named))
	}
	if named[0].Ordinal != 1 || named[1].Ordinal != 2 {
		t.Errorf("ordinals are %d and %d, want 1 and 2", named[0].Ordinal, named[1].Ordinal)
	}
	if named[0].Value != "a" || named[1].Value != int64(2) {
		t.Errorf("values are %v and %v, want a and 2", named[0].Value, named[1].Value)
	}
}

func TestRegexpReplaceKeepsTemplatesApartPerReplacement(t *testing.T) {
	call := func(src, pattern, replacement, flags string) string {
		got, err := sqliteRegexpReplace([]driver.Value{src, pattern, replacement, flags})
		if err != nil {
			t.Fatalf("regexp_replace(%q, %q, %q, %q): %v", src, pattern, replacement, flags, err)
		}
		return got.(string)
	}
	for i := range 2 {
		if got := call("Doe, Jane", `^(\w+), (\w+)$`, `\2 \1`, ""); got != "Jane Doe" {
			t.Errorf("call %d swapped to %q, want Jane Doe", i, got)
		}
	}
	if got := call("Doe, Jane", `^(\w+), (\w+)$`, `\1`, ""); got != "Doe" {
		t.Errorf("a second replacement on a cached pattern gave %q, want Doe", got)
	}
	if got := call("The The Matrix", `^(the|a|an)\s+`, "", "i"); got != "The Matrix" {
		t.Errorf("title sort gave %q, want The Matrix", got)
	}
}

func BenchmarkRegexpReplace(b *testing.B) {
	for _, bc := range []struct {
		name string
		args []driver.Value
	}{
		{"title sort", []driver.Value{"The Shawshank Redemption", `^(the|a|an)\s+`, "", "i"}},
		{"backreference swap", []driver.Value{"Doe, Jane", `^(\w+), (\w+)$`, `\2 \1`, ""}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := sqliteRegexpReplace(bc.args); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSQLiteDSNEscapesURICharacters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "matinee#1?x.db")
	db, err := NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE probe (id INTEGER)`); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the named file was not the one opened: %v", err)
	}
}

func TestReadsAreMemoryMappedSoConnectionsDoNotQueueOnOnePageCache(t *testing.T) {
	if sqliteMmapBytes() == 0 {
		t.Skip("this platform keeps plain reads")
	}
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "mapped.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	first, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	defer first.Close()
	second, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("second connection: %v", err)
	}
	defer second.Close()
	for name, conn := range map[string]*sql.Conn{"first": first, "second": second} {
		var mapped int64
		if err := conn.QueryRowContext(t.Context(), `PRAGMA mmap_size`).Scan(&mapped); err != nil {
			t.Fatalf("%s connection: %v", name, err)
		}
		if mapped <= 0 {
			t.Errorf("the %s connection reads through the shared page cache, mmap_size = %d", name, mapped)
		}
	}
}
