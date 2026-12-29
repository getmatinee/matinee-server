// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package dbtest opens a private temp-file SQLite database per test, or the scratch PostgreSQL that MATINEE_TEST_DATABASE_URL names
package dbtest

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/google/uuid"
)

func Open(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MATINEE_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "sqlite://" + filepath.Join(t.TempDir(), "test.db")
	}
	backend, _, err := database.ParseURL(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	if backend == database.BackendPostgres {
		dsn = isolatedPostgres(t, dsn)
	}
	db, err := database.NewConnection(dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return db
}

// Each test gets a private schema, since some tables hold rows that survive fixture cleanup
func isolatedPostgres(t *testing.T, dsn string) string {
	t.Helper()
	admin, err := database.NewConnection(dsn)
	if err != nil {
		t.Fatalf("open schema connection: %v", err)
	}
	schema := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse PostgreSQL URL: %v", err)
		}
		query := u.Query()
		query.Set("search_path", schema)
		u.RawQuery = query.Encode()
		return u.String()
	}
	return dsn + " search_path=" + schema
}
