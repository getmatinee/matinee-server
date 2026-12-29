// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package database picks the SQLite or PostgreSQL backend from DATABASE_URL, opens the pool and creates the schema at boot
package database

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type Backend string

const (
	BackendSQLite   Backend = "sqlite"
	BackendPostgres Backend = "postgres"
)

// Packages own /var/lib/matinee through systemd StateDirectory, and containers point at sqlite:///data/matinee.db instead
const DefaultSQLitePath = "/var/lib/matinee/matinee.db"

// The floor still serves a stream while a sweep reads on one core, and the ceiling keeps a large host from holding idle file handles
const (
	sqliteMinConns = 8
	sqliteMaxConns = 16
)

var windowsDrivePath = regexp.MustCompile(`^/[A-Za-z]:[/\\]`)

// Empty selects SQLite at DefaultSQLitePath, sqlite:// URLs and absolute paths select SQLite, postgres URLs and key=value DSNs select PostgreSQL
func ParseURL(raw string) (Backend, string, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return BackendSQLite, DefaultSQLitePath, nil
	case strings.HasPrefix(raw, "postgres://"), strings.HasPrefix(raw, "postgresql://"):
		return BackendPostgres, raw, nil
	case strings.HasPrefix(raw, "sqlite:"):
		path := strings.TrimPrefix(raw, "sqlite:")
		if strings.HasPrefix(path, "///") {
			path = path[2:]
		} else {
			path = strings.TrimPrefix(path, "//")
		}
		// Windows drive paths arrive with a slash before the drive letter, which no Windows file API accepts
		if windowsDrivePath.MatchString(path) {
			path = path[1:]
		}
		if path == "" {
			return "", "", fmt.Errorf("sqlite DATABASE_URL %q carries no path", raw)
		}
		return BackendSQLite, path, nil
	case strings.HasPrefix(raw, "/"), strings.HasPrefix(raw, "./"):
		return BackendSQLite, raw, nil
	case strings.Contains(raw, "host=") || strings.Contains(raw, "dbname="):
		return BackendPostgres, raw, nil
	}
	return "", "", fmt.Errorf("DATABASE_URL %q is not recognized. Use postgres://..., sqlite:///path/to/matinee.db, or leave it unset for the embedded default", raw)
}

func NewConnection(databaseURL string) (*sql.DB, error) {
	backend, target, err := ParseURL(databaseURL)
	if err != nil {
		return nil, err
	}
	switch backend {
	case BackendPostgres:
		return newPostgresConnection(target)
	default:
		return newSQLiteConnection(target)
	}
}

func newPostgresConnection(dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Bounded so bursty scan, stream and websocket work cannot exhaust the Postgres client slots
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	setDialect(postgresDialect{})
	log.Printf("Database: postgres %s", RedactDSN(dsn))
	return db, nil
}

var dsnPasswordRe = regexp.MustCompile(`(password=)\S+`)

func RedactDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		u.User = url.User(u.User.Username())
		return u.String()
	}
	return dsnPasswordRe.ReplaceAllString(dsn, "${1}***")
}

func newSQLiteConnection(path string) (*sql.DB, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, fmt.Errorf("failed to create the database directory: %w", err)
		}
	}

	db, err := sql.Open(sqliteDriverName, sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// WAL keeps readers ahead of the single writer, and an in-memory database is private to one connection
	conns := min(max(runtime.NumCPU(), sqliteMinConns), sqliteMaxConns)
	if path == ":memory:" {
		conns = 1
	}
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to open the database file %s: %w", path, err)
	}

	setDialect(sqliteDialect{})
	log.Printf("Database: sqlite %s", path)
	return db, nil
}

// Checkpoints the WAL and refreshes the SQLite planner statistics before closing, and is a plain close on Postgres
func Close(db *sql.DB) {
	if SQLDialect().Name() == string(BackendSQLite) {
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_, _ = db.Exec(`PRAGMA optimize`)
	}
	_ = db.Close()
}
