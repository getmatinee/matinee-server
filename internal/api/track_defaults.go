// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Which audio and subtitle track a title opens on, decided here for every client

package api

import (
	"strings"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

const originalAudioPreference = "original"

type effectivePreferences struct {
	AudioLanguage             string
	SubtitleLanguage          string
	SubtitlesOff              bool
	SubtitlesWhenForeignAudio bool
}

type libraryOverride struct {
	AudioLanguage    *string
	SubtitleLanguage *string
}

type seriesTrackMemory struct {
	AudioLanguage    string
	SubtitleLanguage *string
	SubtitleForced   bool
}

type resolvedTracks struct {
	AudioLanguage    string `json:"audio_language"`
	SubtitleLanguage string `json:"subtitle_language"`
	SubtitleForced   bool   `json:"subtitle_forced,omitempty"`
}

func mergePreferences(account effectivePreferences, override *libraryOverride) effectivePreferences {
	if override == nil {
		return account
	}
	merged := account
	if override.AudioLanguage != nil && *override.AudioLanguage != "" {
		merged.AudioLanguage = *override.AudioLanguage
	}
	if override.SubtitleLanguage != nil {
		merged.SubtitleLanguage = *override.SubtitleLanguage
		merged.SubtitlesOff = *override.SubtitleLanguage == ""
	}
	return merged
}

func resolveTracks(
	prefs effectivePreferences,
	memory *seriesTrackMemory,
	audio []models.MediaAudioTrack,
	subtitles []models.MediaSubtitleTrack,
	originalLanguage string,
) resolvedTracks {
	chosenAudio := resolveAudio(prefs, memory, audio, originalLanguage)
	subtitle, forced := resolveSubtitle(prefs, memory, subtitles, chosenAudio)
	return resolvedTracks{
		AudioLanguage:    chosenAudio,
		SubtitleLanguage: subtitle,
		SubtitleForced:   forced,
	}
}

func resolveAudio(
	prefs effectivePreferences,
	memory *seriesTrackMemory,
	tracks []models.MediaAudioTrack,
	originalLanguage string,
) string {
	if memory != nil && memory.AudioLanguage != "" {
		if lang := matchAudioLanguage(tracks, memory.AudioLanguage); lang != "" {
			return lang
		}
	}
	wanted := prefs.AudioLanguage
	if wanted == originalAudioPreference {
		wanted = originalLanguage
	}
	if wanted != "" {
		if lang := matchAudioLanguage(tracks, wanted); lang != "" {
			return lang
		}
	}
	for _, track := range tracks {
		if track.Default {
			return languageOf(track.Language)
		}
	}
	if len(tracks) > 0 {
		return languageOf(tracks[0].Language)
	}
	return ""
}

func resolveSubtitle(
	prefs effectivePreferences,
	memory *seriesTrackMemory,
	tracks []models.MediaSubtitleTrack,
	chosenAudio string,
) (string, bool) {
	if memory != nil && memory.SubtitleLanguage != nil {
		if *memory.SubtitleLanguage == "" {
			return "", false
		}
		if lang := matchSubtitleLanguage(tracks, *memory.SubtitleLanguage, memory.SubtitleForced); lang != "" {
			return lang, memory.SubtitleForced
		}
	}
	if prefs.SubtitlesOff {
		return "", false
	}
	if prefs.SubtitleLanguage != "" {
		if lang := matchSubtitleLanguage(tracks, prefs.SubtitleLanguage, false); lang != "" {
			return lang, false
		}
	}
	own := prefs.SubtitleLanguage
	if own == "" && prefs.AudioLanguage != originalAudioPreference {
		own = prefs.AudioLanguage
	}
	if prefs.SubtitlesWhenForeignAudio && own != "" && chosenAudio != "" &&
		!transcode.SameLanguage(chosenAudio, own) {
		if lang := matchSubtitleLanguage(tracks, own, false); lang != "" {
			return lang, false
		}
	}
	if chosenAudio != "" && (prefs.AudioLanguage != "" || prefs.SubtitleLanguage != "") {
		if lang := matchSubtitleLanguage(tracks, chosenAudio, true); lang != "" {
			return lang, true
		}
	}
	return "", false
}

func matchAudioLanguage(tracks []models.MediaAudioTrack, wanted string) string {
	for _, track := range tracks {
		if transcode.SameLanguage(languageOf(track.Language), wanted) {
			return languageOf(track.Language)
		}
	}
	return ""
}

func matchSubtitleLanguage(tracks []models.MediaSubtitleTrack, wanted string, forcedOnly bool) string {
	for _, track := range tracks {
		if !track.Playable || track.Forced != forcedOnly {
			continue
		}
		if transcode.SameLanguage(languageOf(track.Language), wanted) {
			return languageOf(track.Language)
		}
	}
	return ""
}

func languageOf(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}
