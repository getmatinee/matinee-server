// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Copies of a running SQLite database in a folder beside it, with the older ones removed

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/getmatinee/matinee-server/internal/diskspace"
)

const (
	backupFolder = "backups"
	backupStamp  = "20060102T150405Z"
	// Room left on the disk after a copy, so a backup is never what stops the server
	backupReserve     = 512 << 20
	upgradeCopiesKept = 2
)

var (
	scheduledCopyName = regexp.MustCompile(`^matinee-\d{8}T\d{6}Z\.db$`)
	upgradeCopyName   = regexp.MustCompile(`^matinee-before-schema-\d+-\d{8}T\d{6}Z\.db$`)
	unfinishedCopy    = regexp.MustCompile(`^matinee-.*\.db\.partial(-journal)?$`)
)

// Reports a database without a file of its own, as PostgreSQL and a database in memory are
var ErrNoDatabaseFile = errors.New("the database is not a SQLite file")

// Swapped by tests, which cannot fill a disk
var freeSpace = func(folder string) (uint64, error) {
	usage, err := diskspace.Of(folder)
	return usage.Free, err
}

type DatabaseCopy struct {
	Path string
	Size int64
	Time time.Time
}

func BackupFolder(db *sql.DB) (string, error) {
	file, err := databaseFile(db)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), backupFolder), nil
}

func databaseFile(db *sql.DB) (string, error) {
	if SQLDialect().Name() != string(BackendSQLite) {
		return "", ErrNoDatabaseFile
	}
	var file sql.NullString
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file); err != nil {
		return "", fmt.Errorf("failed to find the database file: %w", err)
	}
	if file.String == "" {
		return "", ErrNoDatabaseFile
	}
	return file.String, nil
}

// Scheduled copies, the newest first. The ones taken before an upgrade are not among them
func Backups(db *sql.DB) ([]DatabaseCopy, error) {
	folder, err := BackupFolder(db)
	if err != nil {
		return nil, err
	}
	return copiesIn(folder, scheduledCopyName)
}

func copiesIn(folder string, name *regexp.Regexp) ([]DatabaseCopy, error) {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var copies []DatabaseCopy
	for _, entry := range entries {
		if !name.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		stamp := entry.Name()[len(entry.Name())-len(backupStamp)-len(".db") : len(entry.Name())-len(".db")]
		taken, err := time.Parse(backupStamp, stamp)
		if err != nil {
			continue
		}
		copies = append(copies, DatabaseCopy{Path: filepath.Join(folder, entry.Name()), Size: info.Size(), Time: taken})
	}
	slices.SortFunc(copies, func(a, b DatabaseCopy) int { return b.Time.Compare(a.Time) })
	return copies, nil
}

// Writes a checked copy, then removes all but the newest keep scheduled ones
func Backup(ctx context.Context, db *sql.DB, keep int) (DatabaseCopy, error) {
	written, err := writeCopy(ctx, db, "matinee-")
	if err != nil {
		return DatabaseCopy{}, err
	}
	return written, removeOlder(filepath.Dir(written.Path), scheduledCopyName, max(keep, 1))
}

// Keeps one copy per version, so restarts on a failing upgrade never push out the copy of an earlier version
func backupBeforeUpgrade(db *sql.DB, version int) (DatabaseCopy, error) {
	prefix := fmt.Sprintf("matinee-before-schema-%d-", version)
	written, err := writeCopy(context.Background(), db, prefix)
	if err != nil {
		return DatabaseCopy{}, err
	}
	folder := filepath.Dir(written.Path)
	if err := removeOlder(folder, regexp.MustCompile("^"+prefix), 1); err != nil {
		return DatabaseCopy{}, err
	}
	return written, removeOlder(folder, upgradeCopyName, upgradeCopiesKept)
}

func removeOlder(folder string, name *regexp.Regexp, keep int) error {
	copies, err := copiesIn(folder, name)
	if err != nil {
		return err
	}
	for _, old := range copies[min(keep, len(copies)):] {
		if err := os.Remove(old.Path); err != nil {
			return fmt.Errorf("an old copy could not be removed: %w", err)
		}
	}
	return nil
}

func writeCopy(ctx context.Context, db *sql.DB, prefix string) (DatabaseCopy, error) {
	file, err := databaseFile(db)
	if err != nil {
		return DatabaseCopy{}, err
	}
	folder := filepath.Join(filepath.Dir(file), backupFolder)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return DatabaseCopy{}, err
	}
	removeUnfinished(folder)
	if err := requireRoom(ctx, db, folder); err != nil {
		return DatabaseCopy{}, err
	}

	now := time.Now().UTC().Truncate(time.Second)
	target := filepath.Join(folder, prefix+now.Format(backupStamp)+".db")
	partial := target + ".partial"
	defer os.Remove(partial)
	// SQLite fills an existing empty file, and the copy holds password hashes from its first byte on
	if err := os.WriteFile(partial, nil, 0o600); err != nil {
		return DatabaseCopy{}, err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO $1`, partial); err != nil {
		return DatabaseCopy{}, fmt.Errorf("the copy could not be written: %w", err)
	}
	if err := checkCopy(ctx, partial); err != nil {
		return DatabaseCopy{}, err
	}
	size, err := syncFile(partial)
	if err != nil {
		return DatabaseCopy{}, err
	}
	if err := os.Rename(partial, target); err != nil {
		return DatabaseCopy{}, err
	}
	return DatabaseCopy{Path: target, Size: size, Time: now}, nil
}

// Files a stopped server left behind
func removeUnfinished(folder string) {
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		if unfinishedCopy.MatchString(entry.Name()) {
			_ = os.Remove(filepath.Join(folder, entry.Name()))
		}
	}
}

func requireRoom(ctx context.Context, db *sql.DB, folder string) error {
	var size uint64
	if err := db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count, pragma_page_size`).Scan(&size); err != nil {
		return fmt.Errorf("failed to read the database size: %w", err)
	}
	free, err := freeSpace(folder)
	if err != nil {
		return fmt.Errorf("failed to read the free space of %s: %w", folder, err)
	}
	if free < size+backupReserve {
		return fmt.Errorf("%s has %d MB free and a copy needs %d MB", folder, free>>20, (size+backupReserve)>>20)
	}
	return nil
}

func checkCopy(ctx context.Context, path string) error {
	db, err := sql.Open(sqliteDriverName, "file:"+sqliteURIPath(path)+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&result); err != nil {
		return fmt.Errorf("the copy could not be checked: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("the copy is damaged: %s", result)
	}
	return nil
}

// SQLite leaves a fresh copy in the write cache, where a power cut would take it after the older ones are gone
func syncFile(path string) (int64, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	if err := file.Sync(); err != nil {
		return 0, err
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
