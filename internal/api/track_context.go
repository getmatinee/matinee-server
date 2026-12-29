// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Everything the track resolver needs about one file, read in one statement because a player asks on every episode

package api

import (
	"database/sql"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

type trackContext struct {
	prefs            effectivePreferences
	memory           *seriesTrackMemory
	originalLanguage string
	seriesMediaID    string
}

// The episode chain that finds the series a file belongs to is the one playback_resume.go uses
func (s *Server) trackContextFor(userID, fileID uuid.UUID) trackContext {
	const query = `
		SELECT
			COALESCE(u.preferred_audio_language, ''),
			COALESCE(u.preferred_subtitle_language, ''),
			u.subtitles_when_foreign_audio,
			COALESCE(m.original_language, ''),
			llp.audio_language,
			llp.subtitle_language,
			tvs.media_id,
			stp.audio_language,
			stp.subtitle_language,
			COALESCE(stp.subtitle_forced, FALSE)
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		JOIN users u ON u.id = $1
		LEFT JOIN library_language_prefs llp ON llp.user_id = u.id AND llp.library_id = m.library_id
		LEFT JOIN tv_series tvs ON tvs.media_id = mf.media_id
		LEFT JOIN series_track_prefs stp ON stp.user_id = u.id AND stp.series_media_id = tvs.media_id
		WHERE mf.id = $2`

	var (
		ctx                         trackContext
		overrideAudio, overrideSub  sql.NullString
		seriesID                    sql.NullString
		memoryAudio, memorySubtitle sql.NullString
		memoryForced                bool
	)
	err := s.db.QueryRow(query, userID, fileID).Scan(
		&ctx.prefs.AudioLanguage,
		&ctx.prefs.SubtitleLanguage,
		&ctx.prefs.SubtitlesWhenForeignAudio,
		&ctx.originalLanguage,
		&overrideAudio,
		&overrideSub,
		&seriesID,
		&memoryAudio,
		&memorySubtitle,
		&memoryForced,
	)
	if err != nil {
		if err != sql.ErrNoRows {
			s.logDebug("track context for %s failed: %v", fileID, err)
		}
		return ctx
	}

	if overrideAudio.Valid || overrideSub.Valid {
		override := &libraryOverride{}
		if overrideAudio.Valid {
			override.AudioLanguage = &overrideAudio.String
		}
		if overrideSub.Valid {
			override.SubtitleLanguage = &overrideSub.String
		}
		ctx.prefs = mergePreferences(ctx.prefs, override)
	}
	if seriesID.Valid {
		ctx.seriesMediaID = seriesID.String
	}
	if memoryAudio.Valid || memorySubtitle.Valid {
		memory := &seriesTrackMemory{AudioLanguage: memoryAudio.String, SubtitleForced: memoryForced}
		if memorySubtitle.Valid {
			value := memorySubtitle.String
			memory.SubtitleLanguage = &value
		}
		ctx.memory = memory
	}
	return ctx
}

// Empty choices stay null rather than become an empty string nothing matches
func canonicalPreferencePtr(value *string) any {
	if value == nil {
		return nil
	}
	canonical := canonicalPreference(*value)
	if canonical == "" {
		return nil
	}
	return canonical
}

// Folds a preference into the one ISO 639-2/B spelling the pickers offer, so the saved choice reads back as selected
func canonicalPreference(value string) string {
	if value == originalAudioPreference {
		return value
	}
	return transcode.NormalizeLang(value)
}
