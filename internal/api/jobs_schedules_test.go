// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that periodic schedulers stop on cancellation and that maintenance leaves missing-file removal to a scan

package api

import (
	"context"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/google/uuid"
)

func TestPeriodicJobsStopOnServerCancellation(t *testing.T) {
	for _, phase := range []string{"startup", "between runs"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if phase == "startup" {
					cancel()
				}
				s := &Server{background: ctx}
				s.jobsSettings.set(defaultJobsSettings())
				s.startPeriodicJob(periodicJob{
					id: "test",
					enabled: func(models.JobsSettings) bool {
						if ctx.Err() != nil {
							t.Error("periodic scheduler woke after server cancellation")
							// Ends a runaway scheduler so a regression cannot leave the test in an infinite loop
							runtime.Goexit()
						}
						cancel()
						return false
					},
					hours: func(models.JobsSettings) int { return 1 },
					run:   func(*Server, bool) { t.Error("disabled job ran") },
				})
				time.Sleep(2 * time.Minute)
			})
		})
	}
}

func TestScheduleBroadcasterStopsOnServerCancellation(t *testing.T) {
	for _, phase := range []string{"waiting", "coalescing"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				s := &Server{background: ctx, scheduleDirty: make(chan struct{}, 1)}
				if phase == "coalescing" {
					s.scheduleDirty <- struct{}{}
				}
				s.startScheduleBroadcaster()
				synctest.Wait()
				cancel()
				synctest.Wait()
			})
		})
	}
}

func TestBackgroundDrainWaitsForCallbacksAndRejectsNewWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := &Server{background: ctx}
		started, release := make(chan struct{}), make(chan struct{})
		if !s.startBackground(func() { close(started); <-release }) {
			t.Fatal("background work was refused")
		}
		<-started
		cancel()
		if s.startBackground(func() { t.Error("work started during shutdown") }) {
			t.Fatal("cancelled server admitted work")
		}
		deadline, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if s.backgroundWork.CloseAndWait(deadline) {
			t.Fatal("drain ignored a running callback")
		}
		close(release)
		if !s.backgroundWork.Wait(context.Background()) {
			t.Fatal("callback did not drain")
		}
	})
}

func TestMaintenancePreservesMissingCatalogWithoutRescanningStorage(t *testing.T) {
	for _, retentionDays := range []int{0, 1} {
		f := newAuthzFixture(t)
		f.server.config.MetadataCachePath = t.TempDir()
		f.server.scannerSettings.set(models.ScannerSettings{MissingRetentionDays: retentionDays})
		library := f.seedLibrary(t, true)
		media := f.seedMedia(t, library, "movie")
		file := f.seedFile(t, media, 1)
		f.exec(`UPDATE media_files SET missing_since=$1 WHERE id=$2`, time.Now().AddDate(-1, 0, 0), file)
		f.server.runMaintenance()
		var count int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_files WHERE id=$1`, file).Scan(&count); err != nil || count != 1 {
			t.Fatalf("maintenance removed missing-file identity without a scan, retention=%d count=%d error=%v", retentionDays, count, err)
		}
	}
}

func TestMaintenanceKeepsTheLastFinishedScanOfEveryLibrary(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MetadataCachePath = t.TempDir()
	library := f.seedLibrary(t, true)
	job := func(kind, status string, days int) uuid.UUID {
		id, ended := uuid.New(), time.Now().AddDate(0, 0, -days)
		f.exec(`INSERT INTO library_jobs (id, library_id, job_type, status, created_at, completed_at) VALUES ($1, $2, $3, $4, $5, $5)`,
			id, library, kind, status, ended)
		return id
	}
	kept := map[uuid.UUID]bool{
		job("scan", "completed", 40): true, job("scan", "completed", 50): false,
		job("scan", "failed", 35): false, job("scan", "failed", 5): true,
		job("metadata_refresh", "completed", 40): false,
	}
	f.server.runMaintenance()
	for id, want := range kept {
		var count int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM library_jobs WHERE id = $1`, id).Scan(&count); err != nil || (count == 1) != want {
			t.Errorf("job %s is kept = %v, want %v, err = %v", id, count == 1, want, err)
		}
	}
}

// The schedules panel, the activation stamps and Run now all read one job table, so a job is in all three or in none
func TestEveryScheduledJobIsListedStampedAndRunnable(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.plugins = &plugins.Manager{}
	off, on := false, true
	all := func(enabled *bool) models.JobsSettings {
		js := defaultJobsSettings()
		js.CastSyncEnabled, js.CertificationSyncEnabled, js.IntroDetectEnabled = enabled, enabled, enabled
		js.LyricsFetchEnabled, js.MaintenanceEnabled, js.DatabaseBackupEnabled = enabled, enabled, enabled
		js.TrickplayPregenEnabled = *enabled
		return js
	}
	f.server.stampJobActivations(all(&off), all(&on))
	stamps := f.server.jobLastRuns()
	listed := []string{}
	for _, schedule := range f.server.jobSchedulesPayload()["schedules"].([]jobSchedule) {
		listed = append(listed, schedule.ID)
	}
	want := []string{"auto_scan", "cast_sync", "certification_sync", "trickplay_pregen", "intro_detect", "lyrics_fetch", "maintenance"}
	if usesSQLite() {
		want = append(want, databaseBackupJob)
	}
	if !slices.Equal(listed, want) {
		t.Fatalf("schedules = %v, want %v", listed, want)
	}
	for _, id := range want[1:] {
		if _, ok := stamps[id+jobActivatedSuffix]; !ok {
			t.Errorf("%s was switched on without an activation stamp", id)
		}
	}
	if code := f.do(t, http.MethodPost, "/api/admin/jobs/schedules/unknown/run", "", f.adminToken, false).Code; code != http.StatusNotFound {
		t.Errorf("an unknown job answered %d", code)
	}
}
