// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin transcoding settings, their persistence and live application to the transcoder

package api

import (
	"io"
	"net/http"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func defaultTranscodingSettings() models.TranscodingSettings {
	return models.TranscodingSettings{
		TrickplayInterval:    transcode.TrickplayInterval,
		SegmentDuration:      4,
		MaxRemoteHeight:      1080,
		MaxRemoteBitrateKbps: 6000,
		HWAccelOverride:      "auto",
		SoftwarePreset:       "auto",
		HLSCacheMaxGB:        10,
		TrickplayCacheMaxGB:  50,
		DownloadCacheMaxGB:   20,
	}
}

func (s *Server) getTranscodingSettingsHandler(c *gin.Context) {
	c.JSON(http.StatusOK, s.currentTranscodingSettings())
}

func (s *Server) updateTranscodingSettingsHandler(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	previous := s.currentTranscodingSettings()
	payload, err := patchSetting(previous, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if err := s.persistTranscodingSettings(payload); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not persist transcoding settings"})
		return
	}
	payload = s.currentTranscodingSettings()

	s.transcoder.SetSegmentDuration(payload.SegmentDuration)
	s.transcoder.SetSoftwarePreset(payload.SoftwarePreset)
	s.applyCacheBudgets(payload)
	// The HLS cache follows its cap within a minute, while the other two would wait for the next render or maintenance run
	if payload.TrickplayCacheMaxGB != previous.TrickplayCacheMaxGB || payload.DownloadCacheMaxGB != previous.DownloadCacheMaxGB {
		s.startBackground(func() {
			s.enforceTrickplayCap()
			transcode.PruneDownloadCache(s.downloadBaseDir(), s.downloadCacheMaxBytes())
			s.checkTrickplayCapacity()
		})
	}
	applied := s.transcoder.SetEncoderPreference(payload.HWAccelOverride)

	c.JSON(http.StatusOK, gin.H{
		"message":  "Transcoding settings updated",
		"backend":  string(applied.Applied),
		"rejected": applied.Rejected,
		"reason":   applied.Reason,
	})
}

// Budgets under half a gigabyte cannot hold one film and zero would prune everything, so both fall back to the default
func clampCacheGB(v, fallback float64) float64 {
	if v < 0.5 {
		return fallback
	}
	return v
}

// Every budget is entered in GB and applied in binary gigabytes, the unit the usage figures are shown in
func cacheBudgetBytes(gb float64) int64 {
	return int64(gb * float64(1<<30))
}

func (s *Server) trickplayCacheMaxBytes() int64 {
	return cacheBudgetBytes(s.currentTranscodingSettings().TrickplayCacheMaxGB)
}

// The streaming cache is bounded inside the transcoder, while the preview and download caps are read from the settings
func (s *Server) applyCacheBudgets(settings models.TranscodingSettings) {
	if s.transcoder != nil {
		s.transcoder.SetMaxCacheBytes(cacheBudgetBytes(settings.HLSCacheMaxGB))
	}
}

// The streaming figure is the one the last prune measured, since walking every live segment would compete with the writers
func (s *Server) getCacheUsageHandler(c *gin.Context) {
	usage := gin.H{"hls_bytes": int64(0), "trickplay_bytes": int64(0), "download_bytes": transcode.DownloadCacheSize(s.downloadBaseDir())}
	if s.transcoder != nil {
		usage["hls_bytes"] = s.transcoder.CacheBytes()
	}
	if size, err := s.trickplayCacheBytes(c.Request.Context()); err == nil {
		usage["trickplay_bytes"] = size
	}
	c.JSON(http.StatusOK, usage)
}

// The env vars seed the stored settings on a fresh install, so they work before anyone opens the tab, and the admin owns them from then on
func (s *Server) loadTranscodingSettings() {
	seed := defaultTranscodingSettings()
	if s.config.SegmentDuration > 0 {
		seed.SegmentDuration = s.config.SegmentDuration
	}
	seed.HLSCacheMaxGB = clampCacheGB(s.config.HLSCacheMaxGB, seed.HLSCacheMaxGB)
	seed.TrickplayCacheMaxGB = clampCacheGB(s.config.TrickplayCacheMaxGB, seed.TrickplayCacheMaxGB)
	seed.DownloadCacheMaxGB = clampCacheGB(s.config.DownloadCacheMaxGB, seed.DownloadCacheMaxGB)
	if err := transcodingSettingsBlob.seed(s.db, &s.transcodingSettings, seed); err != nil {
		s.logDebug("transcoding settings seed failed: %v", err)
	}
	settings := s.currentTranscodingSettings()
	if s.transcoder != nil {
		s.transcoder.SetSegmentDuration(settings.SegmentDuration)
		s.transcoder.SetSoftwarePreset(settings.SoftwarePreset)
		s.transcoder.SetEncoderPreference(settings.HWAccelOverride)
	}
	s.applyCacheBudgets(settings)
}

// Blobs stored without the budget fields read them as zero, which normalize turns back into the defaults instead of pruning every cache to nothing
var transcodingSettingsBlob = appSetting[models.TranscodingSettings]{key: "transcoding", defaults: defaultTranscodingSettings, normalize: normalizeTranscodingSettings}

func (s *Server) persistTranscodingSettings(settings models.TranscodingSettings) error {
	return transcodingSettingsBlob.put(s.db, &s.transcodingSettings, settings)
}

func (s *Server) currentTranscodingSettings() models.TranscodingSettings {
	return transcodingSettingsBlob.get(s.db, &s.transcodingSettings)
}

func (s *Server) effectiveMaxHeight(requested int) int {
	return cappedHeight(requested, s.currentTranscodingSettings().MaxRemoteHeight)
}

// The height a session may reach. Zero asks for the original, which the admin's cap bounds like any taller request
func cappedHeight(requested, limit int) int {
	if requested <= 0 || requested > limit {
		return limit
	}
	return requested
}

// Segment length is bounded so HLS players can buffer, and the height cap stops at 8K
const (
	minSegmentDuration = 2.0
	maxSegmentDuration = 10.0
	maxRemoteHeight    = 4320
)

func normalizeTranscodingSettings(payload models.TranscodingSettings) models.TranscodingSettings {
	switch {
	case payload.SegmentDuration <= 0:
		payload.SegmentDuration = 4
	case payload.SegmentDuration < minSegmentDuration:
		payload.SegmentDuration = minSegmentDuration
	case payload.SegmentDuration > maxSegmentDuration:
		payload.SegmentDuration = maxSegmentDuration
	}
	switch {
	case payload.MaxRemoteHeight <= 0:
		payload.MaxRemoteHeight = 1080
	case payload.MaxRemoteHeight > maxRemoteHeight:
		payload.MaxRemoteHeight = maxRemoteHeight
	}
	if payload.MaxRemoteBitrateKbps < 0 {
		payload.MaxRemoteBitrateKbps = 0
	}
	// The direct-play refusal is meaningless without a cap to measure against
	if payload.MaxRemoteBitrateKbps == 0 {
		payload.DirectPlayBitrateCap = false
	}
	switch payload.HWAccelOverride {
	case "auto", "software", "nvenc", "qsv", "vaapi":
	default:
		payload.HWAccelOverride = "auto"
	}
	if payload.SoftwarePreset != "auto" && !transcode.ValidSoftwarePreset(payload.SoftwarePreset) {
		payload.SoftwarePreset = "auto"
	}
	return clampCacheBudgets(payload)
}

func clampCacheBudgets(settings models.TranscodingSettings) models.TranscodingSettings {
	defaults := defaultTranscodingSettings()
	if !transcode.ValidTrickplayInterval(settings.TrickplayInterval) {
		settings.TrickplayInterval = defaults.TrickplayInterval
	}
	settings.HLSCacheMaxGB = clampCacheGB(settings.HLSCacheMaxGB, defaults.HLSCacheMaxGB)
	settings.TrickplayCacheMaxGB = clampCacheGB(settings.TrickplayCacheMaxGB, defaults.TrickplayCacheMaxGB)
	settings.DownloadCacheMaxGB = clampCacheGB(settings.DownloadCacheMaxGB, defaults.DownloadCacheMaxGB)
	return settings
}
