// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin scanner settings, covering defaults, normalization, and persistence

package api

import (
	"io"
	"net/http"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
)

// One month covers a drive swap or a re-rip, and the entry stays hidden the whole time
const defaultMissingRetentionDays = 30

const defaultChangeDetectionPollMinutes = 5

func defaultScannerSettings() models.ScannerSettings {
	return models.ScannerSettings{
		MissingRetentionDays:       defaultMissingRetentionDays,
		AutoScanIntervalHours:      24,
		ChangeDetectionPollMinutes: defaultChangeDetectionPollMinutes,
	}
}

var scannerSettingsBlob = appSetting[models.ScannerSettings]{key: "scanner", defaults: defaultScannerSettings, normalize: normalizeScannerSettings}

func normalizeScannerSettings(settings models.ScannerSettings) models.ScannerSettings {
	if settings.MissingRetentionDays < 0 {
		settings.MissingRetentionDays = 0
	}
	if settings.MissingRetentionDays > 365 {
		settings.MissingRetentionDays = 365
	}
	settings.AutoScanIntervalHours = clampIntDefault(settings.AutoScanIntervalHours, 24, 24*30)
	if settings.ChangeDetectionPollMinutes <= 0 {
		settings.ChangeDetectionPollMinutes = defaultChangeDetectionPollMinutes
	}
	settings.ChangeDetectionPollMinutes = min(max(settings.ChangeDetectionPollMinutes, 2), 60)
	return settings
}

func (s *Server) getScannerSettingsHandler(c *gin.Context) {
	c.JSON(http.StatusOK, s.currentScannerSettings())
}

func (s *Server) updateScannerSettingsHandler(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	prev := s.currentScannerSettings()
	payload, err := patchSetting(prev, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if err := scannerSettingsBlob.put(s.db, &s.scannerSettings, payload); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not persist scanner settings"})
		return
	}
	settings := s.currentScannerSettings()
	if !prev.AutoScanEnabled() && settings.AutoScanEnabled() {
		s.markJobActivated("auto_scan")
	}
	s.reloadWatches()
	s.notifySchedules()
	c.JSON(http.StatusOK, settings)
}

func (s *Server) currentScannerSettings() models.ScannerSettings {
	return scannerSettingsBlob.get(s.db, &s.scannerSettings)
}
