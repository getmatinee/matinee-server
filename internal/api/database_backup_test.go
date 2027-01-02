// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the scheduled database backup, from its settings to the warning a failure leaves

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/plugins"
)

func TestTheDatabaseBackupReportsItsCopiesAndItsFailure(t *testing.T) {
	f := newAuthzFixture(t)
	if !usesSQLite() {
		t.Skip("PostgreSQL servers have no such job")
	}
	f.server.plugins = &plugins.Manager{}
	t.Cleanup(func() { databaseBackupFailed.Store(0) })
	folder, err := database.BackupFolder(f.db)
	if err != nil {
		t.Fatal(err)
	}
	job := func() jobSchedule {
		t.Helper()
		for _, schedule := range f.server.jobSchedulesPayload()["schedules"].([]jobSchedule) {
			if schedule.ID == databaseBackupJob {
				return schedule
			}
		}
		t.Fatal("the job is not listed")
		return jobSchedule{}
	}
	if got := job(); !got.Enabled || got.IntervalMinutes != 24*60 || got.Extra["folder"] != folder || got.Extra["copies"] != 0 {
		t.Fatalf("a new server lists %+v", got)
	}

	f.server.runDatabaseBackup(false)
	if got := job(); got.LastRun == nil || got.Extra["copies"] != 1 || got.Extra["latest_bytes"].(int64) == 0 {
		t.Errorf("after a backup the job reads %+v", got)
	}

	// Something in the way of the folder stands for every disk error
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.server.runDatabaseBackup(false)
	problems := f.server.keepProblems(problemKindDatabaseBackup)
	if len(problems) != 1 || problems[0].Params["error"] == "" {
		t.Fatalf("problems after a failure = %+v", problems)
	}
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	f.server.runDatabaseBackup(false)
	if _, err := os.Stat(folder); err == nil {
		t.Error("the schedule tried again at once, which reads the whole database every minute on a full disk")
	}
	f.server.runDatabaseBackup(true)
	if copies, err := filepath.Glob(filepath.Join(folder, "*.db")); err != nil || len(copies) != 1 {
		t.Errorf("run now wrote %v, %v", copies, err)
	}
	if got := f.server.keepProblems(problemKindDatabaseBackup); len(got) != 0 {
		t.Errorf("the warning stays after a backup that worked: %+v", got)
	}
}

func TestTheDatabaseBackupSettingsAreHeldInRange(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.replaceProblems(problemKindDatabaseBackup, []Problem{{ID: problemKindDatabaseBackup, Level: "error"}})
	recorder := f.do(t, http.MethodPut, "/api/settings/jobs", `{"database_backup_enabled":false,"database_backup_keep":500,"database_backup_interval_hours":-4}`, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("settings answered %d: %s", recorder.Code, recorder.Body)
	}
	var got struct {
		Enabled *bool `json:"database_backup_enabled"`
		Keep    int   `json:"database_backup_keep"`
		Hours   int   `json:"database_backup_interval_hours"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Enabled == nil || *got.Enabled || got.Keep != 60 || got.Hours != 1 {
		t.Errorf("stored %+v, want it off with 60 copies and one hour", got)
	}
	if left := f.server.keepProblems(problemKindDatabaseBackup); len(left) != 0 {
		t.Errorf("switching the backup off leaves its warning: %+v", left)
	}
}
