// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// SQL constructs that cannot be written once for both engines, while the SQLite driver wrapper handles placeholder and NOW spelling

package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Advisory lock key, since two Postgres nodes booting at once collide on system catalog indexes
const migrationLockKey = 8710423

const accountLockKey = 8710424

// Fold keys compare against a Go-lowercased pattern, and EpochDiff is in fractional seconds
type Dialect interface {
	Name() string
	Fold(expr string) string
	GroupConcat(expr, sep, orderBy string) string
	FirstOrdered(expr, orderBy string) string
	ClaimRowClause(of string) string
	LockRowClause() string
	Year(expr string) string
	EpochDiff(a, b string) string
	CastTimestamp(placeholder string) string
	JSONObject(args ...string) string
	JSONMerge(a, b string) string
	LockMigrations(db *sql.DB) (func(), error)
	LockAccounts(ctx context.Context, tx *sql.Tx) error
	TableExists(db *sql.DB, name string) (bool, error)
}

var activeDialect Dialect = postgresDialect{}

func setDialect(d Dialect) {
	activeDialect = d
}

// Set once at boot by NewConnection before any query runs, and immutable afterwards
func SQLDialect() Dialect {
	return activeDialect
}

type postgresDialect struct{}

func (postgresDialect) Name() string { return string(BackendPostgres) }

func (postgresDialect) Fold(expr string) string { return "lower(" + expr + ")" }

func (postgresDialect) GroupConcat(expr, sep, orderBy string) string {
	if orderBy != "" {
		return fmt.Sprintf("string_agg(%s, '%s' ORDER BY %s)", expr, sep, orderBy)
	}
	return fmt.Sprintf("string_agg(%s, '%s')", expr, sep)
}

func (postgresDialect) FirstOrdered(expr, orderBy string) string {
	return fmt.Sprintf("(array_agg(%[1]s ORDER BY %[2]s) FILTER (WHERE %[1]s IS NOT NULL))[1]", expr, orderBy)
}

func (postgresDialect) ClaimRowClause(of string) string {
	if of != "" {
		return "FOR UPDATE OF " + of + " SKIP LOCKED"
	}
	return "FOR UPDATE SKIP LOCKED"
}

func (postgresDialect) LockRowClause() string { return "FOR UPDATE" }

func (postgresDialect) Year(expr string) string {
	return "EXTRACT(YEAR FROM " + expr + ")"
}

func (postgresDialect) EpochDiff(a, b string) string {
	return fmt.Sprintf("EXTRACT(EPOCH FROM (%s - %s))", a, b)
}

func (postgresDialect) CastTimestamp(placeholder string) string {
	return placeholder + "::timestamptz"
}

func (postgresDialect) JSONObject(args ...string) string {
	// The casts give bare placeholders a type jsonb_build_object cannot infer
	cast := make([]string, len(args))
	for i, a := range args {
		cast[i] = "CAST(" + a + " AS TEXT)"
	}
	return "jsonb_build_object(" + strings.Join(cast, ", ") + ")"
}

func (postgresDialect) JSONMerge(a, b string) string {
	return "(" + a + " || " + b + ")"
}

func (postgresDialect) LockMigrations(db *sql.DB) (func(), error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open the migration lock connection: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to take the migration lock: %w", err)
	}
	return func() {
		_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey)
		_ = conn.Close()
	}, nil
}

// Held until the transaction ends, so the first administrator and the last unlocked one are decided one transaction at a time
func (postgresDialect) LockAccounts(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, accountLockKey)
	return err
}

// to_regclass follows search_path, so a test schema sees only its own tables
func (postgresDialect) TableExists(db *sql.DB, name string) (bool, error) {
	var exists bool
	err := db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists)
	return exists, err
}

type sqliteDialect struct{}

func (sqliteDialect) Name() string { return string(BackendSQLite) }

func (sqliteDialect) Fold(expr string) string { return "ufold(" + expr + ")" }

func (sqliteDialect) GroupConcat(expr, sep, orderBy string) string {
	if orderBy != "" {
		return fmt.Sprintf("group_concat(%s, '%s' ORDER BY %s)", expr, sep, orderBy)
	}
	return fmt.Sprintf("group_concat(%s, '%s')", expr, sep)
}

func (sqliteDialect) FirstOrdered(expr, orderBy string) string {
	// group_concat skips NULLs and char 31 is the unit separator no stored value carries, so the prefix before it is the first value
	g := fmt.Sprintf("group_concat(%s, char(31) ORDER BY %s)", expr, orderBy)
	return fmt.Sprintf("CASE WHEN instr(%[1]s, char(31)) > 0 THEN substr(%[1]s, 1, instr(%[1]s, char(31)) - 1) ELSE %[1]s END", g)
}

// SQLite has no row locks, and every write transaction opens with BEGIN IMMEDIATE, which serializes writers
func (sqliteDialect) ClaimRowClause(string) string { return "" }

func (sqliteDialect) LockRowClause() string { return "" }

func (sqliteDialect) Year(expr string) string {
	return "CAST(strftime('%Y', " + expr + ") AS INTEGER)"
}

func (sqliteDialect) EpochDiff(a, b string) string {
	return fmt.Sprintf("(unixepoch(%s,'subsec') - unixepoch(%s,'subsec'))", a, b)
}

func (sqliteDialect) CastTimestamp(placeholder string) string { return placeholder }

func (sqliteDialect) JSONObject(args ...string) string {
	return "json_object(" + strings.Join(args, ", ") + ")"
}

func (sqliteDialect) JSONMerge(a, b string) string {
	return "json_patch(" + a + ", " + b + ")"
}

func (sqliteDialect) LockMigrations(*sql.DB) (func(), error) {
	return func() {}, nil
}

// BEGIN IMMEDIATE already holds the database write lock until the transaction ends
func (sqliteDialect) LockAccounts(context.Context, *sql.Tx) error { return nil }

func (sqliteDialect) TableExists(db *sql.DB, name string) (bool, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = $1`, name).Scan(&count)
	return count > 0, err
}
