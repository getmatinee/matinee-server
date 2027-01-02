// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin scheduled-job settings, covering defaults, normalization and persistence

package api

import (
	"io"
	"net/http"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func defaultJobsSettings() models.JobsSettings {
	return models.JobsSettings{
		CastSyncIntervalHours:          6,
		CastSyncMaxMembers:             metadata.DefaultCastLimit,
		CastSyncRetryHours:             7 * 24,
		CertificationSyncIntervalHours: 6,
		TrickplayPregenEnabled:         false,
		TrickplayPregenIntervalHours:   24,
		TrickplayPregenWorkers:         1,
		TrickplayPregenPriority:        pregenPriorityLow,
		IntroDetectIntervalHours:       24,
		LyricsFetchIntervalHours:       24,
		MaintenanceIntervalHours:       24,
		DatabaseBackupIntervalHours:    24,
		DatabaseBackupKeep:             7,
	}
}

// Zero takes the default, and anything else is held between 1 and upper
func clampIntDefault(value, def, upper int) int {
	if value == 0 {
		return def
	}
	return min(max(value, 1), upper)
}

func normalizeJobsSettings(settings models.JobsSettings) models.JobsSettings {
	settings.CastSyncIntervalHours = clampIntDefault(settings.CastSyncIntervalHours, 6, 720)
	settings.CastSyncMaxMembers = clampIntDefault(settings.CastSyncMaxMembers, metadata.DefaultCastLimit, 100)
	settings.CastSyncRetryHours = clampIntDefault(settings.CastSyncRetryHours, 7*24, 8760)
	settings.CertificationSyncIntervalHours = clampIntDefault(settings.CertificationSyncIntervalHours, 6, 720)
	settings.TrickplayPregenIntervalHours = clampIntDefault(settings.TrickplayPregenIntervalHours, 24, 720)
	settings.TrickplayPregenWorkers = clampIntDefault(settings.TrickplayPregenWorkers, 1, transcode.MaxPregenWorkers)
	if settings.TrickplayPregenPriority != pregenPriorityNormal {
		settings.TrickplayPregenPriority = pregenPriorityLow
	}
	settings.IntroDetectIntervalHours = clampIntDefault(settings.IntroDetectIntervalHours, 24, 720)
	settings.LyricsFetchIntervalHours = clampIntDefault(settings.LyricsFetchIntervalHours, 24, 720)
	settings.MaintenanceIntervalHours = clampIntDefault(settings.MaintenanceIntervalHours, 24, 720)
	settings.DatabaseBackupIntervalHours = clampIntDefault(settings.DatabaseBackupIntervalHours, 24, 720)
	settings.DatabaseBackupKeep = clampIntDefault(settings.DatabaseBackupKeep, 7, 60)
	return settings
}

func (s *Server) getJobsSettingsHandler(c *gin.Context) {
	c.JSON(http.StatusOK, s.currentJobsSettings())
}

func (s *Server) updateJobsSettingsHandler(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	prev := s.currentJobsSettings()
	payload, err := patchSetting(prev, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if err := s.persistJobsSettings(payload); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not persist job settings"})
		return
	}
	settings := s.currentJobsSettings()
	s.stampJobActivations(prev, settings)
	if !databaseBackupEnabled(settings) {
		s.replaceProblems(problemKindDatabaseBackup, nil)
	}
	s.notifySchedules()
	s.startBackground(s.checkTrickplayCapacity)
	c.JSON(http.StatusOK, settings)
}

// Flags flipped on get an activation stamp, so the sweeper does not fire at once on the ancient last-run timestamp
func (s *Server) stampJobActivations(prev, next models.JobsSettings) {
	for _, job := range periodicJobs {
		if !job.enabled(prev) && job.enabled(next) {
			s.markJobActivated(job.id)
		}
	}
}

var jobsSettingsBlob = appSetting[models.JobsSettings]{key: "jobs", defaults: defaultJobsSettings, normalize: normalizeJobsSettings}

func (s *Server) currentJobsSettings() models.JobsSettings {
	return jobsSettingsBlob.get(s.db, &s.jobsSettings)
}

func (s *Server) persistJobsSettings(settings models.JobsSettings) error {
	return jobsSettingsBlob.put(s.db, &s.jobsSettings, settings)
}
