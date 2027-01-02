// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scheduled database backup, which SQLite servers run and PostgreSQL servers never show

package api

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
)

const databaseBackupJob = "database_backup"

// Full disks stay full for a while, and every attempt reads the whole database
const databaseBackupRetry = time.Hour

var (
	databaseBackupRunning atomic.Bool
	databaseBackupFailed  atomic.Int64
)

func databaseBackupEnabled(js models.JobsSettings) bool {
	return settingsval.BoolDefault(js.DatabaseBackupEnabled, true)
}

func usesSQLite() bool {
	return database.SQLDialect().Name() == string(database.BackendSQLite)
}

func (s *Server) runDatabaseBackup(manual bool) {
	if !manual && time.Since(time.Unix(databaseBackupFailed.Load(), 0)) < databaseBackupRetry {
		return
	}
	if !databaseBackupRunning.CompareAndSwap(false, true) {
		return
	}
	s.notifySchedules()
	defer s.notifySchedules()
	defer databaseBackupRunning.Store(false)

	started := time.Now()
	written, err := database.Backup(s.bgCtx(), s.db, s.currentJobsSettings().DatabaseBackupKeep)
	if s.bgCtx().Err() != nil || errors.Is(err, database.ErrNoDatabaseFile) {
		return
	}
	if err != nil {
		databaseBackupFailed.Store(time.Now().Unix())
		s.sweepLogf("warn", "Database backup failed: %v", err)
		s.replaceProblems(problemKindDatabaseBackup, []Problem{{
			ID: problemKindDatabaseBackup, Level: "error", Kind: problemKindDatabaseBackup, Code: "problems.databaseBackupFailed",
			Params: map[string]string{"error": err.Error()},
			Log:    "The database has no current backup",
		}})
		return
	}
	databaseBackupFailed.Store(0)
	s.replaceProblems(problemKindDatabaseBackup, nil)
	s.writeJobStamp(databaseBackupJob)
	s.sweepLogf("info", "Database backup: wrote %s with %d MB in %s", written.Path, written.Size>>20, time.Since(started).Round(time.Millisecond))
}

func (s *Server) databaseBackupExtra() map[string]any {
	folder, err := database.BackupFolder(s.db)
	if err != nil {
		return nil
	}
	copies, err := database.Backups(s.db)
	if err != nil {
		s.logDebug("database backup: the folder %s could not be read: %v", folder, err)
	}
	var latest, total int64
	for i, item := range copies {
		if i == 0 {
			latest = item.Size
		}
		total += item.Size
	}
	return map[string]any{"folder": folder, "copies": len(copies), "latest_bytes": latest, "total_bytes": total}
}
