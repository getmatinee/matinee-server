// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Server-wide settings and the runtime application of the debug flag, time zone, default library grants and the home network announcement

package api

import (
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/discovery"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/product"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func defaultServerSettings() models.ServerSettings {
	return models.ServerSettings{
		DefaultLanguage:           defaultUILanguage,
		DefaultTheme:              "dark",
		HourFormat:                "24",
		MinResumeSeconds:          120,
		WatchedThresholdPercent:   90,
		MaxPauseMinutesVideo:      60,
		RequireRegistrationSecret: true,
	}
}

// Ten minutes is the most playback a title may need before it resumes. Zero resumes everything
const maxMinResumeSeconds = 600

var serverSettingsBlob = appSetting[models.ServerSettings]{key: "server", defaults: defaultServerSettings, normalize: normalizeServerSettings}

func normalizeServerSettings(s models.ServerSettings) models.ServerSettings {
	s.DefaultLanguage = normalizeUILanguage(s.DefaultLanguage)
	s.DefaultTheme = normalizeUITheme(s.DefaultTheme)
	if s.DefaultTheme == "" {
		s.DefaultTheme = "dark"
	}
	switch s.HourFormat {
	case "12", "24":
	default:
		s.HourFormat = "24"
	}
	if s.Timezone != "" {
		if _, err := time.LoadLocation(s.Timezone); err != nil {
			s.Timezone = ""
		}
	}
	s.MinResumeSeconds = min(max(s.MinResumeSeconds, 0), maxMinResumeSeconds)
	if s.WatchedThresholdPercent <= 0 || s.WatchedThresholdPercent > 100 {
		s.WatchedThresholdPercent = 90
	}
	if s.MaxConcurrentStreams < 0 {
		s.MaxConcurrentStreams = 0
	}
	s.MaxPauseMinutesVideo = clampPauseMinutes(s.MaxPauseMinutesVideo)
	s.MaxPauseMinutesAudio = clampPauseMinutes(s.MaxPauseMinutesAudio)
	s.DefaultLibraryIDs = normalizeLibraryIDList(s.DefaultLibraryIDs)
	s.PublicWebURL = normalizePublicURL(s.PublicWebURL)
	s.PublicAPIURL = normalizePublicAPIURL(s.PublicAPIURL)
	s.LocalDiscoveryName = normalizeDiscoveryName(s.LocalDiscoveryName)
	return s
}

// DNS-SD instance names are one label of at most 63 bytes, and dots would read as label separators to some browsers
func normalizeDiscoveryName(name string) string {
	name = strings.Join(strings.Fields(strings.ReplaceAll(name, ".", " ")), " ")
	for len(name) > 63 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name)
}

// The admin's name, or the host name, or the product name on a host without one
func discoveryName(settings models.ServerSettings) string {
	if settings.LocalDiscoveryName != "" {
		return settings.LocalDiscoveryName
	}
	if host := normalizeDiscoveryName(discovery.HostName()); host != "" {
		return host
	}
	return product.Name
}

// One TXT string holds 255 bytes, key and equals sign included
const discoveryURLLimit = 255 - len("url=")

// The public API address without the /api the apps add themselves, or the public web address. Empty when the admin set neither or it would not fit the record
func discoveryURL(settings models.ServerSettings) string {
	address := strings.TrimSuffix(normalizePublicAPIURL(settings.PublicAPIURL), "/api")
	if address == "" {
		address = normalizePublicURL(settings.PublicWebURL)
	}
	if len(address) > discoveryURLLimit {
		return ""
	}
	return address
}

// Runs at start and after every settings change, and does nothing before the listener knows its port
func (s *Server) applyDiscovery() {
	port := int(s.listenPort.Load())
	if s.discovery == nil || port == 0 {
		return
	}
	settings := s.currentServerSettings()
	if !settings.LocalDiscoveryEnabled() {
		s.discovery.Apply(nil)
		return
	}
	s.discovery.Apply(&discovery.Announcement{Name: discoveryName(settings), Port: port, Version: product.Version, Scheme: "http", URL: discoveryURL(settings)})
}

// Zero means unlimited, and the cap is one week in minutes
func clampPauseMinutes(v int) int {
	if v < 0 {
		return 0
	}
	if v > 10080 {
		return 10080
	}
	return v
}

func normalizeLibraryIDList(ids []string) []string {
	if len(ids) == 0 {
		return ids
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		key := id.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

func (s *Server) getServerSettingsHandler(c *gin.Context) {
	settings := s.currentServerSettings()
	c.JSON(http.StatusOK, settings)
}

func (s *Server) updateServerSettingsHandler(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	current := s.currentServerSettings()
	payload, err := patchSetting(current, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	payload.BrandLogoPath = current.BrandLogoPath
	if payload.PublicWebURL != "" && normalizePublicURL(payload.PublicWebURL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid public web URL"})
		return
	}
	if payload.PublicAPIURL != "" && normalizePublicURL(payload.PublicAPIURL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid public API URL"})
		return
	}
	if err := s.persistServerSettings(payload); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not persist server settings"})
		return
	}
	settings := s.currentServerSettings()
	s.applyDebug(settings.Debug)
	s.publishProblems()
	go s.applyDiscovery()
	if settings.AllowSelfRegistration && settings.RequireRegistrationSecret {
		if err := s.ensureUnusedRegistrationSecret(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not ensure registration secret"})
			return
		}
	}
	c.JSON(http.StatusOK, settings)
}

// Seeds the settings row from the DEBUG env var on first boot, then primes the debug flag and gin mode from it
func (s *Server) initRuntimeServerSettings() {
	seed := defaultServerSettings()
	seed.Debug = s.config.Debug
	if err := serverSettingsBlob.seed(s.db, &s.serverSettings, seed); err != nil {
		s.logDebug("server settings seed failed: %v", err)
	}
	s.applyDebug(s.currentServerSettings().Debug)
}

// Gin logs its own debug output only while debug logging is on. Tests keep the test mode they set
func (s *Server) applyDebug(on bool) {
	s.debug.Store(on)
	if gin.Mode() == gin.TestMode {
		return
	}
	if on {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
}

func (s *Server) currentServerSettings() models.ServerSettings {
	return serverSettingsBlob.get(s.db, &s.serverSettings)
}

// Ids of deleted libraries drop out through the SELECT join
func (s *Server) grantDefaultLibraries(userID uuid.UUID) {
	parsed := parseUUIDs(s.currentServerSettings().DefaultLibraryIDs)
	if len(parsed) == 0 {
		return
	}
	_, _ = s.db.Exec(`
		INSERT INTO library_permissions (library_id, user_id)
		SELECT l.id, $1 FROM libraries l WHERE l.id IN `+database.In(2, len(parsed))+`
		ON CONFLICT DO NOTHING
	`, database.Expand([]any{userID}, parsed)...)
}

func (s *Server) persistServerSettings(settings models.ServerSettings) error {
	return serverSettingsBlob.put(s.db, &s.serverSettings, settings)
}
