// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin administration, covering registries, catalog, install, enable and disable, config and logs

package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/product"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func getPluginExtensions(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"metadata_providers": metadata.ExternalProviderIDs(),
		"scanners":           plugins.ScannerIDs(),
	})
}

func (s *Server) listPluginRegistries(c *gin.Context) {
	rows, err := s.db.Query(`SELECT id, url, name, created_at FROM plugin_registries ORDER BY created_at`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list registries"})
		return
	}
	defer rows.Close()
	type registryEntry struct {
		ID        string    `json:"id"`
		URL       string    `json:"url"`
		Name      string    `json:"name"`
		CreatedAt time.Time `json:"created_at"`
	}
	registries := []registryEntry{}
	for rows.Next() {
		var r registryEntry
		if err := rows.Scan(&r.ID, &r.URL, &r.Name, &r.CreatedAt); err != nil {
			s.logDebug("plugins: skipped a row that failed to scan: %v", err)
			continue
		}
		registries = append(registries, r)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list registries"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"registries": registries})
}

func (s *Server) addPluginRegistry(c *gin.Context) {
	var payload struct {
		URL string `json:"url"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil || strings.TrimSpace(payload.URL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Registry url required"})
		return
	}
	url := strings.TrimSpace(payload.URL)
	if !strings.HasPrefix(url, "https://") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Registry url must be https"})
		return
	}
	if url == plugins.DefaultRegistryURL {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The official Matinee registry is already configured"})
		return
	}

	reg, _, err := plugins.FetchRegistry(url, plugins.ChannelStable)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if _, err := s.db.Exec(`
		INSERT INTO plugin_registries (url, name) VALUES ($1, $2)
		ON CONFLICT (url) DO UPDATE SET name = EXCLUDED.name
	`, url, reg.Name); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save registry"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"url": url, "name": reg.Name, "plugin_count": len(reg.Plugins)})
}

func (s *Server) updatePluginCatalog(c *gin.Context) {
	var payload struct {
		Channel string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil ||
		(payload.Channel != plugins.ChannelStable && payload.Channel != plugins.ChannelDevelopment) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Channel must be stable or development"})
		return
	}
	if err := s.persistPluginsSettings(models.PluginsSettings{Channel: payload.Channel}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save channel"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"channel": payload.Channel})
}

func (s *Server) deletePluginRegistry(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid registry id"})
		return
	}
	_, _ = s.db.Exec(`DELETE FROM plugin_registries WHERE id = $1`, id)
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

func (s *Server) getPluginCatalog(c *gin.Context) {
	rows, err := s.db.Query(`SELECT url FROM plugin_registries ORDER BY created_at`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list registries"})
		return
	}
	var custom []string
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err != nil {
			s.logDebug("plugins: skipped a row that failed to scan: %v", err)
			continue
		}
		custom = append(custom, url)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list registries"})
		return
	}

	channel := s.currentPluginsSettings().Channel
	installed := s.installedPluginVersions()

	type catalogEntry struct {
		plugins.RegistryEntry
		RegistryURL      string `json:"registry_url"`
		RegistryName     string `json:"registry_name"`
		LatestVersion    string `json:"latest_version"`
		InstalledVersion string `json:"installed_version,omitempty"`
		UpdateAvailable  bool   `json:"update_available"`
	}
	catalog := []catalogEntry{}
	errors := []string{}
	seen := map[string]bool{}
	for _, source := range plugins.CatalogSources(custom, channel) {
		reg, _, fetchErr := plugins.FetchRegistry(source.URL, source.Channel)
		if fetchErr != nil {
			errors = append(errors, source.URL+": "+fetchErr.Error())
			continue
		}
		for _, entry := range reg.Plugins {
			if seen[entry.ID] {
				continue
			}
			seen[entry.ID] = true
			latest := entry.LatestCompatible(product.Version)
			if latest == nil || plugins.UnknownScope(entry.Scopes) != "" {
				continue
			}
			ce := catalogEntry{
				RegistryEntry: entry,
				RegistryURL:   source.URL,
				RegistryName:  reg.Name,
				LatestVersion: latest.Version,
			}
			if v, ok := installed[entry.ID]; ok {
				ce.InstalledVersion = v
				ce.UpdateAvailable = plugins.UpdateAvailable(v, latest.Version)
			}
			catalog = append(catalog, ce)
		}
	}
	c.JSON(http.StatusOK, gin.H{"plugins": catalog, "errors": errors, "channel": channel})
}

func (s *Server) registryChannel(url string) string {
	return plugins.EffectiveChannel(url, s.currentPluginsSettings().Channel)
}

func (s *Server) installedPluginVersions() map[string]string {
	out := map[string]string{}
	rows, err := s.db.Query(`SELECT plugin_id, version FROM plugins`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			s.logDebug("plugins: skipped a row that failed to scan: %v", err)
			continue
		}
		out[id] = version
	}
	if rows.Err() != nil {
		return map[string]string{}
	}
	return out
}

func jsonOrEmpty(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	return json.RawMessage(raw)
}

func pluginConfigFields(manifest []byte) []plugins.ConfigField {
	var parsed plugins.Manifest
	_ = json.Unmarshal(manifest, &parsed)
	return parsed.Config
}

// Every password becomes the read mask, so the config can be shipped to the browser
func (s *Server) maskedPluginConfig(manifest, stored []byte) map[string]any {
	fields := pluginConfigFields(manifest)
	return plugins.ReplacePasswords(fields, s.plugins.OpenConfig(fields, stored), func(string) string { return secretMask })
}

// Missing keys keep their stored value and a null removes one. List entries find their stored password by id
func mergePluginConfig(fields []plugins.ConfigField, payload, stored map[string]any) map[string]any {
	merged := make(map[string]any, len(stored)+len(payload))
	maps.Copy(merged, stored)
	for key, value := range payload {
		if value == nil {
			delete(merged, key)
			continue
		}
		merged[key] = value
	}
	for _, field := range fields {
		submitted, present := payload[field.Key]
		switch field.Type {
		case "password":
			existing, _ := stored[field.Key].(string)
			var value *string
			if text, ok := submitted.(string); ok {
				value = &text
			} else if present && submitted != nil {
				continue
			}
			if resolved := resolveSecretField(present, value, existing); resolved != "" {
				merged[field.Key] = resolved
			} else {
				delete(merged, field.Key)
			}
		case "list":
			if entries, ok := submitted.([]any); ok {
				merged[field.Key] = mergePluginList(field.Fields, entries, stored[field.Key])
			}
		}
	}
	return merged
}

// The submitted entries replace the stored ones, and one without an id gets its own. Anything that is no object is dropped
func mergePluginList(fields []plugins.ConfigField, submitted []any, stored any) []any {
	existing := map[string]map[string]any{}
	entries, _ := stored.([]any)
	for _, entry := range entries {
		if values, ok := entry.(map[string]any); ok {
			id, _ := values["id"].(string)
			existing[id] = values
		}
	}
	merged := make([]any, 0, len(submitted))
	for _, entry := range submitted {
		values, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		id, _ := values["id"].(string)
		known := existing[id]
		if id == "" {
			id, known = uuid.NewString(), nil
		}
		result := mergePluginConfig(fields, values, known)
		result["id"] = id
		merged = append(merged, result)
	}
	return merged
}

// Plugins read files only below the media root, as the folders of every library do. One that is not there may only be offline
func (s *Server) pluginMediaFolder(folder string) (full string, found bool, err error) {
	if folder == "" {
		return "", false, nil
	}
	full = mediapath.Resolve(s.config.MediaPath, folder)
	if !mediapath.Within(s.config.MediaPath, full) {
		return "", false, errors.New("the folder must lie in the media folder of Matinee")
	}
	info, err := os.Stat(full)
	return full, err == nil && info.IsDir(), nil
}

func (s *Server) listInstalledPlugins(c *gin.Context) {
	rows, err := s.db.Query(`
		SELECT plugin_id, name, version, COALESCE(registry_url, ''), enabled, manifest, config, installed_at
		FROM plugins ORDER BY name
	`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list plugins"})
		return
	}
	defer rows.Close()

	type installedPlugin struct {
		PluginID    string          `json:"plugin_id"`
		Name        string          `json:"name"`
		Version     string          `json:"version"`
		RegistryURL string          `json:"registry_url"`
		Enabled     bool            `json:"enabled"`
		Manifest    json.RawMessage `json:"manifest"`
		Config      map[string]any  `json:"config"`
		InstalledAt time.Time       `json:"installed_at"`
		Status      plugins.Status  `json:"status"`
	}
	installed := []installedPlugin{}
	for rows.Next() {
		var p installedPlugin
		// json.RawMessage destination cannot take the string SQLite delivers for a TEXT column
		var manifest, config []byte
		if err := rows.Scan(&p.PluginID, &p.Name, &p.Version, &p.RegistryURL, &p.Enabled,
			&manifest, &config, &p.InstalledAt); err != nil {
			s.logDebug("plugins: skipped a row that failed to scan: %v", err)
			continue
		}
		p.Manifest = jsonOrEmpty(manifest)
		p.Config = s.maskedPluginConfig(manifest, config)
		p.Status = s.plugins.StatusFor(p.PluginID)
		installed = append(installed, p)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list plugins"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"plugins": installed})
}

func (s *Server) installPlugin(c *gin.Context) {
	// Scopes are the ones the admin was shown and approved, and the registry may list none beyond them
	var payload struct {
		RegistryURL string   `json:"registry_url"`
		PluginID    string   `json:"plugin_id"`
		Scopes      []string `json:"scopes"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil || payload.RegistryURL == "" || payload.PluginID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "registry_url and plugin_id required"})
		return
	}

	reg, baseURL, err := plugins.FetchRegistry(payload.RegistryURL, s.registryChannel(payload.RegistryURL))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var entry *plugins.RegistryEntry
	for idx := range reg.Plugins {
		if reg.Plugins[idx].ID == payload.PluginID {
			entry = &reg.Plugins[idx]
			break
		}
	}
	if entry == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Plugin not found in registry"})
		return
	}
	version := entry.LatestCompatible(product.Version)
	if version == nil || plugins.UnknownScope(entry.Scopes) != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No version compatible with this server"})
		return
	}
	if unapproved := entry.UnapprovedScopes(payload.Scopes); len(unapproved) > 0 {
		jsonError(c, http.StatusConflict, ErrPluginScopeConsent, "The plugin asks for permissions you have not approved", gin.H{"scopes": unapproved})
		return
	}
	var installedVersion string
	if err := s.db.QueryRow(`SELECT version FROM plugins WHERE plugin_id = $1`, entry.ID).Scan(&installedVersion); err != nil && err != sql.ErrNoRows {
		s.logDebug("plugins: installed version lookup failed for %s: %v", entry.ID, err)
	}
	if installedVersion != "" && plugins.CompareVersions(version.Version, installedVersion) < 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "Registry offers an older version than the installed one"})
		return
	}

	manifest, err := s.plugins.Install(*entry, *version, baseURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	manifestJSON, _ := json.Marshal(manifest)
	if _, err := s.db.Exec(`
		INSERT INTO plugins (plugin_id, name, version, registry_url, enabled, manifest, updated_at)
		VALUES ($1, $2, $3, $4, TRUE, $5, NOW())
		ON CONFLICT (plugin_id) DO UPDATE SET
			name = EXCLUDED.name, version = EXCLUDED.version, registry_url = EXCLUDED.registry_url,
			enabled = TRUE, manifest = EXCLUDED.manifest, updated_at = NOW()
	`, manifest.ID, manifest.Name, manifest.Version, payload.RegistryURL, string(manifestJSON)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not record plugin"})
		return
	}

	if err := s.plugins.Load(manifest.ID); err != nil {
		c.JSON(http.StatusOK, gin.H{"installed": true, "load_error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"installed": true, "plugin_id": manifest.ID, "version": manifest.Version})
}

func (s *Server) setPluginEnabled(enabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		pluginID := c.Param("pluginId")
		// An instance that will not stop keeps its events and schedules, so the row may not claim otherwise
		if !enabled {
			if err := s.plugins.Unload(pluginID); err != nil {
				s.logDebug("plugin %s unload failed: %v", pluginID, err)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not stop the plugin. It keeps running and stays enabled"})
				return
			}
		}
		res, err := s.db.Exec(`UPDATE plugins SET enabled = $1, updated_at = NOW() WHERE plugin_id = $2`, enabled, pluginID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update plugin"})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "Plugin not found"})
			return
		}
		if enabled {
			if err := s.plugins.Load(pluginID); err != nil {
				c.JSON(http.StatusOK, gin.H{"enabled": true, "load_error": err.Error()})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"enabled": enabled})
	}
}

func (s *Server) removePlugin(c *gin.Context) {
	pluginID := c.Param("pluginId")
	if err := s.plugins.Remove(pluginID); err != nil {
		s.logDebug("plugin %s removal failed: %v", pluginID, err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not remove plugin"})
		return
	}
	_, _ = s.db.Exec(`DELETE FROM plugins WHERE plugin_id = $1`, pluginID)
	_, _ = s.db.Exec(`DELETE FROM plugin_storage WHERE plugin_id = $1`, pluginID)
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}

func (s *Server) updatePluginConfig(c *gin.Context) {
	pluginID := c.Param("pluginId")
	var payload map[string]any
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid config payload"})
		return
	}
	var enabled bool
	var manifest, stored []byte
	err := s.db.QueryRow(`SELECT enabled, manifest, config FROM plugins WHERE plugin_id = $1`, pluginID).Scan(&enabled, &manifest, &stored)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Plugin not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save config"})
		return
	}
	fields := pluginConfigFields(manifest)
	sealed, err := s.plugins.SealConfig(fields, mergePluginConfig(fields, payload, s.plugins.OpenConfig(fields, stored)))
	if err == nil {
		_, err = s.db.Exec(`UPDATE plugins SET config = $1, updated_at = NOW() WHERE plugin_id = $2`, sealed, pluginID)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save config"})
		return
	}
	answer := gin.H{"saved": true}
	if enabled {
		if err := s.plugins.Load(pluginID); err != nil {
			answer["load_error"] = err.Error()
		}
	}
	c.JSON(http.StatusOK, answer)
}
