// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the schema version record and the upgrade steps on SQLite, or on the scratch PostgreSQL that MATINEE_TEST_DATABASE_URL names

package database

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Adds a PostgreSQL schema that is dropped after the test and returns the URL that selects it
func scratchPostgresURL(t *testing.T, dsn string) string {
	t.Helper()
	schema := "schema_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := NewConnection(dsn)
	if err != nil {
		t.Fatalf("open the scratch server: %v", err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Errorf("drop schema: %v", err)
		}
	})
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse the scratch URL: %v", err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// Empty database of the backend under test, without any schema
func openScratch(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "sqlite://" + filepath.Join(t.TempDir(), "scratch-"+uuid.NewString()+".db")
	if pg := os.Getenv("MATINEE_TEST_DATABASE_URL"); pg != "" {
		dsn = scratchPostgresURL(t, pg)
	}
	db, err := NewConnection(dsn)
	if err != nil {
		t.Fatalf("open scratch database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// withVersion false leaves out the version table, which no Matinee release ever creates
func applyReleasedSchema(t *testing.T, db *sql.DB, withVersion bool) {
	t.Helper()
	for i, stmt := range releasedSchema {
		if !withVersion && strings.Contains(stmt, "schema_version") {
			continue
		}
		if _, err := db.Exec(schemaDDL(stmt)); err != nil {
			t.Fatalf("released schema statement %d: %v", i+1, err)
		}
	}
	if withVersion {
		if _, err := db.Exec(`INSERT INTO schema_version (version) VALUES (1)`); err != nil {
			t.Fatalf("record version 1: %v", err)
		}
	}
}

func recordedVersions(t *testing.T, db *sql.DB) []int {
	t.Helper()
	rows, err := db.Query(`SELECT version FROM schema_version ORDER BY version`)
	if err != nil {
		t.Fatalf("read versions: %v", err)
	}
	defer rows.Close()
	var versions []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan version: %v", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read versions: %v", err)
	}
	return versions
}

func hasColumn(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	_, err := db.Exec(`SELECT ` + column + ` FROM ` + table + ` WHERE 1 = 0`)
	return err == nil
}

// The probe step adds a column no real table has, so whether it ran is visible without a schema diff
func probeSteps(fail bool) []schemaStep {
	return []schemaStep{{version: 2, apply: func(tx *sql.Tx) error {
		if _, err := tx.Exec(`ALTER TABLE users ADD COLUMN step_probe INTEGER`); err != nil {
			return err
		}
		if fail {
			return errors.New("step failed after its first statement")
		}
		return nil
	}}}
}

func TestSchemaVersionRecordAndUpgrade(t *testing.T) {
	t.Run("a fresh database is built from baseSchema and stamped at the latest version", func(t *testing.T) {
		db := openScratch(t)
		if err := runMigrations(db, probeSteps(false)); err != nil {
			t.Fatal(err)
		}
		if got := recordedVersions(t, db); !slices.Equal(got, []int{2}) {
			t.Errorf("versions = %v, want [2]", got)
		}
		if hasColumn(t, db, "users", "step_probe") {
			t.Error("a fresh database ran an upgrade step")
		}
	})

	t.Run("a database with tables but no version is refused", func(t *testing.T) {
		db := openScratch(t)
		applyReleasedSchema(t, db, false)
		err := runMigrations(db, probeSteps(false))
		if err == nil || !strings.Contains(err.Error(), "records no schema version") {
			t.Fatalf("error = %v, want the missing-version refusal", err)
		}
		if hasColumn(t, db, "users", "step_probe") {
			t.Error("an unversioned database took a step")
		}
	})

	t.Run("a version 1 database takes the pending step once", func(t *testing.T) {
		db := openScratch(t)
		applyReleasedSchema(t, db, true)
		if err := runMigrations(db, probeSteps(false)); err != nil {
			t.Fatal(err)
		}
		if got := recordedVersions(t, db); !slices.Equal(got, []int{1, 2}) {
			t.Errorf("versions = %v, want [1 2]", got)
		}
		if !hasColumn(t, db, "users", "step_probe") {
			t.Error("the pending step did not run")
		}
		// The step is not idempotent, so running it a second time would fail here
		if err := runMigrations(db, probeSteps(false)); err != nil {
			t.Fatalf("second boot: %v", err)
		}
		if got := recordedVersions(t, db); !slices.Equal(got, []int{1, 2}) {
			t.Errorf("versions after the second boot = %v, want [1 2]", got)
		}
	})

	t.Run("a failing step leaves the database at its version", func(t *testing.T) {
		db := openScratch(t)
		applyReleasedSchema(t, db, true)
		if err := runMigrations(db, probeSteps(true)); err == nil {
			t.Fatal("the failing step reported success")
		}
		if got := recordedVersions(t, db); !slices.Equal(got, []int{1}) {
			t.Errorf("versions = %v, want [1]", got)
		}
		if hasColumn(t, db, "users", "step_probe") {
			t.Error("the failed step left its column behind")
		}
	})

	t.Run("a database newer than the server is refused", func(t *testing.T) {
		db := openScratch(t)
		applyReleasedSchema(t, db, true)
		if _, err := db.Exec(`INSERT INTO schema_version (version) VALUES (99)`); err != nil {
			t.Fatal(err)
		}
		err := runMigrations(db, nil)
		if err == nil || !strings.Contains(err.Error(), "newer than this server supports") {
			t.Errorf("error = %v, want the newer-version refusal", err)
		}
	})

	t.Run("steps must follow each other without a gap", func(t *testing.T) {
		db := openScratch(t)
		gap := []schemaStep{{version: 3, apply: func(*sql.Tx) error { return nil }}}
		if err := runMigrations(db, gap); err == nil {
			t.Error("a step list with a gap was accepted")
		}
	})
}

var checkClauseRe = regexp.MustCompile(`CHECK \((?:[^()]|\([^()]*\))*\)`)

func normalizeDDL(sql string) string {
	sql = strings.Join(strings.Fields(sql), " ")
	return strings.ReplaceAll(sql, "IF NOT EXISTS ", "")
}

// Sorted lines that ignore column order, since an added column lands at the end of its table
func describeSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var lines []string
	collect := func(query string, args ...any) {
		t.Helper()
		rows, err := db.Query(query, args...)
		if err != nil {
			t.Fatalf("describe %q: %v", query, err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]sql.NullString, len(columns))
			scans := make([]any, len(columns))
			for i := range values {
				scans[i] = &values[i]
			}
			if err := rows.Scan(scans...); err != nil {
				t.Fatalf("describe scan: %v", err)
			}
			parts := make([]string, len(values))
			for i, v := range values {
				parts[i] = v.String
			}
			lines = append(lines, strings.Join(parts, " | "))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("describe %q: %v", query, err)
		}
	}

	if SQLDialect().Name() == string(BackendPostgres) {
		collect(`SELECT 'column', table_name, column_name, data_type, is_nullable, column_default,
			CAST(character_maximum_length AS TEXT), CAST(numeric_precision AS TEXT), CAST(numeric_scale AS TEXT)
			FROM information_schema.columns WHERE table_schema = current_schema()`)
		collect(`SELECT 'index', tablename, indexname, replace(indexdef, current_schema() || '.', '')
			FROM pg_indexes WHERE schemaname = current_schema()`)
		collect(`SELECT 'constraint', c.conrelid::regclass::text, c.conname, pg_get_constraintdef(c.oid)
			FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace WHERE n.nspname = current_schema()`)
		collect(`SELECT 'trigger', event_object_table, trigger_name, action_statement
			FROM information_schema.triggers WHERE trigger_schema = current_schema()`)
		slices.Sort(lines)
		return lines
	}

	var tables []string
	rows, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		var ddl sql.NullString
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
		for _, check := range checkClauseRe.FindAllString(normalizeDDL(ddl.String), -1) {
			lines = append(lines, "check | "+name+" | "+check)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, table := range tables {
		collect(fmt.Sprintf(`SELECT 'column', '%s', name, type, "notnull", dflt_value, pk FROM pragma_table_info('%s')`, table, table))
		collect(fmt.Sprintf(`SELECT 'foreign key', '%s', "table", "from", "to", on_update, on_delete FROM pragma_foreign_key_list('%s')`, table, table))
		collect(fmt.Sprintf(`SELECT 'unique', '%s', il."unique", il.origin, il.partial, group_concat(ii.name, ',')
			FROM pragma_index_list('%s') il JOIN pragma_index_info(il.name) ii
			WHERE il.origin <> 'c' GROUP BY il.name`, table, table))
	}
	var named []string
	idx, err := db.Query(`SELECT type, name, sql FROM sqlite_master WHERE type IN ('index', 'trigger') AND sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	for idx.Next() {
		var kind, name, ddl string
		if err := idx.Scan(&kind, &name, &ddl); err != nil {
			t.Fatal(err)
		}
		named = append(named, kind+" | "+name+" | "+normalizeDDL(ddl))
	}
	if err := idx.Err(); err != nil {
		t.Fatal(err)
	}
	lines = append(lines, named...)
	slices.Sort(lines)
	return lines
}

func TestSchemaStepsReproduceTheBaseSchema(t *testing.T) {
	fresh := openScratch(t)
	if err := RunMigrations(fresh); err != nil {
		t.Fatalf("fresh schema: %v", err)
	}
	if got := recordedVersions(t, fresh); !slices.Equal(got, []int{baselineSchemaVersion + len(schemaSteps)}) {
		t.Errorf("fresh versions = %v, want only the latest", got)
	}
	upgraded := openScratch(t)
	applyReleasedSchema(t, upgraded, true)
	if err := RunMigrations(upgraded); err != nil {
		t.Fatalf("upgrade from version 1: %v", err)
	}

	want, got := describeSchema(t, fresh), describeSchema(t, upgraded)
	for _, line := range want {
		if !slices.Contains(got, line) {
			t.Errorf("the upgraded database lacks %s", line)
		}
	}
	for _, line := range got {
		if !slices.Contains(want, line) {
			t.Errorf("the upgraded database has %s, which a fresh one does not", line)
		}
	}
	if v := recordedVersions(t, upgraded); v[len(v)-1] != baselineSchemaVersion+len(schemaSteps) {
		t.Errorf("upgraded versions = %v, want the latest last", v)
	}
}
