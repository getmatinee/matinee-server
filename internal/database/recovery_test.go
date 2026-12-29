// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Crash and full-volume tests preserve committed catalog data and allow writes after recovery

package database

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func checkSQLiteIntegrity(t *testing.T, db *sql.DB) {
	t.Helper()
	var result string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil || result != "ok" {
		t.Fatalf("database integrity = %q, %v", result, err)
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("database has dangling references")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteRecoversCommittedDataAfterProcessKill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.db")
	db, err := NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	seed := seedRoundTrip(t, db)
	Close(db)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLiteRecoveryWriter$")
	cmd.Env = append(os.Environ(), "MATINEE_RECOVERY_DB="+path)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready, readErr := bufio.NewReader(stdout).ReadString('\n')
	if ready != "ready\n" || readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("writer did not open its transaction: %q, %v", ready, readErr)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("writer exited without being killed")
	}
	db, err = NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer Close(db)
	assertRoundTrip(t, db, seed, "after process kill")
	var value string
	if err := db.QueryRow(`SELECT value FROM app_settings WHERE key='crash_committed'`).Scan(&value); err != nil || value != "saved" {
		t.Fatalf("committed WAL data lost: %q, %v", value, err)
	}
	checkSQLiteIntegrity(t, db)
	if _, err := db.Exec(`UPDATE media SET overview='write after restart' WHERE id=$1`, seed.media); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteRecoveryWriter(t *testing.T) {
	path := os.Getenv("MATINEE_RECOVERY_DB")
	if path == "" {
		t.Skip("subprocess fixture")
	}
	db, err := NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_settings(key,value) VALUES('crash_committed','saved')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`UPDATE media SET title='uncommitted replacement'`, `DELETE FROM playlist_tracks`, `DELETE FROM media_file_fingerprints`} {
		if _, err := tx.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("ready")
	<-t.Context().Done()
}

func TestSQLiteFullVolumeRollbackAndRecovery(t *testing.T) {
	root := os.Getenv("MATINEE_TEST_FULL_VOLUME")
	if root == "" {
		t.Skip("requires a disposable volume smaller than 64 MiB")
	}
	dir, err := os.MkdirTemp(root, "matinee-full-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "full.db")
	db, err := NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	seed := seedRoundTrip(t, db)
	Close(db)
	db, err = NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer Close(db)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	filler := filepath.Join(dir, "fill")
	file, err := os.Create(filler)
	if err != nil {
		t.Fatal(err)
	}
	var written int
	block := make([]byte, 64<<10)
	for written < 64<<20 {
		n, writeErr := file.Write(block)
		written += n
		if writeErr != nil {
			err = writeErr
			break
		}
	}
	_ = file.Close()
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("volume did not exhaust within 64 MiB: %v", err)
	}
	_, writeErr := tx.ExecContext(t.Context(), `UPDATE media SET overview=$1 WHERE id=$2`, strings.Repeat("x", 1<<20), seed.media)
	if writeErr == nil {
		writeErr = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	var coded interface{ Code() int }
	if !errors.As(writeErr, &coded) || coded.Code()&255 != 13 {
		t.Fatalf("expected SQLITE_FULL, got %v", writeErr)
	}
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	assertRoundTrip(t, db, seed, "after full volume")
	var overview sql.NullString
	if err := db.QueryRow(`SELECT overview FROM media WHERE id=$1`, seed.media).Scan(&overview); err != nil || overview.Valid {
		t.Fatalf("failed write remained visible: %v, %v", overview, err)
	}
	checkSQLiteIntegrity(t, db)
	if _, err := db.Exec(`UPDATE media SET overview='space recovered' WHERE id=$1`, seed.media); err != nil {
		t.Fatal(err)
	}
	t.Logf("Recovered after filling %d bytes of the disposable volume", written)
}

func TestSQLiteStoppedBackupRestoresCatalog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	db, err := NewConnection("sqlite://" + path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	seed := seedRoundTrip(t, db)
	Close(db)
	backup := filepath.Join(t.TempDir(), "restored.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		source, err := os.Open(path + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		target, err := os.Create(backup + suffix)
		if err != nil {
			source.Close()
			t.Fatal(err)
		}
		_, err = io.Copy(target, source)
		closeErr := target.Close()
		source.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("backup copy: %v, %v", err, closeErr)
		}
	}
	restored, err := NewConnection("sqlite://" + backup)
	if err != nil {
		t.Fatal(err)
	}
	defer Close(restored)
	assertRoundTrip(t, restored, seed, "restored backup")
	checkSQLiteIntegrity(t, restored)
}
