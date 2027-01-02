// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a database copy can be used in place of the original, and which older copies and failures it leaves

package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func openFileDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	if os.Getenv("MATINEE_TEST_DATABASE_URL") != "" {
		t.Skip("PostgreSQL has its own backup tools")
	}
	folder := t.TempDir()
	db, err := NewConnection("sqlite://" + filepath.Join(folder, "matinee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, filepath.Join(folder, backupFolder)
}

func folderNames(t *testing.T, folder string) []string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func reportFreeSpace(t *testing.T, free uint64) {
	t.Helper()
	previous := freeSpace
	freeSpace = func(string) (uint64, error) { return free, nil }
	t.Cleanup(func() { freeSpace = previous })
}

func TestARestoredCopyHoldsTheDataAndFindsIt(t *testing.T) {
	db, _ := openFileDatabase(t)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	album := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Album', 'music')`, album)
	for n := range 300 {
		exec(`INSERT INTO media_files (media_id, file_path, title) VALUES ($1, $2, $3)`, album, fmt.Sprintf("a/%d.flac", n), fmt.Sprintf("Filler %d", n))
	}
	// Gaps in the row numbers, which a copy closes
	exec(`DELETE FROM media_files WHERE title LIKE 'Filler 1%'`)
	exec(`INSERT INTO media_files (media_id, file_path, title) VALUES ($1, 'a/last.flac', 'Der Überläufer')`, album)

	written, err := Backup(context.Background(), db, 7)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(written.Path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want the password hashes readable by the server alone", info.Mode().Perm())
	}
	if written.Size != info.Size() || written.Size == 0 {
		t.Errorf("size = %d, the file has %d", written.Size, info.Size())
	}

	restored := filepath.Join(t.TempDir(), "matinee.db")
	data, err := os.ReadFile(written.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(restored, data, 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := NewConnection("sqlite://" + restored)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := RunMigrations(second); err != nil {
		t.Fatalf("the server does not start on the copy: %v", err)
	}
	var found string
	predicate, args := TrackSearchPredicate("mf", 1, "überläufer")
	if err := second.QueryRow(`SELECT mf.title FROM media_files mf WHERE `+predicate, args...).Scan(&found); err != nil || found != "Der Überläufer" {
		t.Errorf("the search in the copy found %q: %v", found, err)
	}
	var count int
	if err := second.QueryRow(`SELECT COUNT(*) FROM media_files`).Scan(&count); err != nil || count != 190 {
		t.Errorf("the copy holds %d tracks, want 190: %v", count, err)
	}
}

func TestOnlyTheNewestScheduledCopiesStay(t *testing.T) {
	db, folder := openFileDatabase(t)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"matinee-20260101T030000Z.db", "matinee-20260102T030000Z.db", "matinee-20260103T030000Z.db",
		"matinee-before-schema-1-20250101T030000Z.db", "my-own-copy.db", "matinee-20260104T030000Z.db.partial",
	} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	written, err := Backup(context.Background(), db, 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"matinee-20260103T030000Z.db", filepath.Base(written.Path), "matinee-before-schema-1-20250101T030000Z.db", "my-own-copy.db"}
	if got := folderNames(t, folder); !slices.Equal(got, want) {
		t.Errorf("folder = %v, want %v", got, want)
	}
	copies, err := Backups(db)
	if err != nil || len(copies) != 2 || copies[0].Path != written.Path {
		t.Errorf("copies = %+v, %v, want the new one first", copies, err)
	}
}

func TestACopyIsRefusedWithoutRoomAndLeavesTheOldOnes(t *testing.T) {
	db, folder := openFileDatabase(t)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	first, err := Backup(context.Background(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	reportFreeSpace(t, backupReserve)
	if _, err := Backup(context.Background(), db, 1); err == nil || !strings.Contains(err.Error(), "MB free") {
		t.Errorf("error = %v, want the missing room named", err)
	}
	if got := folderNames(t, folder); !slices.Equal(got, []string{filepath.Base(first.Path)}) {
		t.Errorf("folder = %v, want the earlier copy alone", got)
	}
}

func TestAnUpgradeKeepsACopyOfTheVersionBefore(t *testing.T) {
	db, folder := openFileDatabase(t)
	applyReleasedSchema(t, db, true)
	if err := runMigrations(db, nil); err != nil {
		t.Fatal(err)
	}
	if got := folderNames(t, folder); len(got) != 0 {
		t.Fatalf("a database that needs no upgrade was copied: %v", got)
	}

	// An upgrade that fails at every start must not fill the disk
	for range 2 {
		if err := runMigrations(db, probeSteps(true)); err == nil {
			t.Fatal("the failing step reported success")
		}
		time.Sleep(1100 * time.Millisecond)
	}
	if err := runMigrations(db, probeSteps(false)); err != nil {
		t.Fatal(err)
	}
	got := folderNames(t, folder)
	if len(got) != 1 || !strings.HasPrefix(got[0], "matinee-before-schema-1-") {
		t.Fatalf("folder = %v, want one copy of version 1", got)
	}
	before, err := sql.Open(sqliteDriverName, "file:"+filepath.Join(folder, got[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	if versions := recordedVersions(t, before); !slices.Equal(versions, []int{1}) || hasColumn(t, before, "users", "step_probe") {
		t.Errorf("the copy is at versions %v, want the state before the upgrade", versions)
	}
	if err := runMigrations(db, probeSteps(false)); err != nil {
		t.Fatal(err)
	}
	if again := folderNames(t, folder); !slices.Equal(again, got) {
		t.Errorf("the next start copied again: %v", again)
	}
}

func TestAnUpgradeWithoutACopyChangesNothing(t *testing.T) {
	db, _ := openFileDatabase(t)
	applyReleasedSchema(t, db, true)
	reportFreeSpace(t, 0)
	if err := runMigrations(db, probeSteps(false)); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("error = %v, want the upgrade refused", err)
	}
	if got := recordedVersions(t, db); !slices.Equal(got, []int{1}) || hasColumn(t, db, "users", "step_probe") {
		t.Errorf("versions = %v, want the database untouched", got)
	}
}
