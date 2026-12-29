// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The plugins settings blob, holding the release channel the built-in official registry is read on

package api

import (
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
)

func defaultPluginsSettings() models.PluginsSettings {
	return models.PluginsSettings{Channel: plugins.ChannelStable}
}

// Anything but the development channel reads as stable
func normalizePluginsSettings(settings models.PluginsSettings) models.PluginsSettings {
	if settings.Channel != plugins.ChannelDevelopment {
		settings.Channel = plugins.ChannelStable
	}
	return settings
}

var pluginsSettingsBlob = appSetting[models.PluginsSettings]{key: "plugins", defaults: defaultPluginsSettings, normalize: normalizePluginsSettings}

func (s *Server) persistPluginsSettings(settings models.PluginsSettings) error {
	return pluginsSettingsBlob.put(s.db, &s.pluginsSettings, settings)
}

func (s *Server) currentPluginsSettings() models.PluginsSettings {
	return pluginsSettingsBlob.get(s.db, &s.pluginsSettings)
}
