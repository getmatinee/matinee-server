// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-user playback preferences including the subtitle appearance, next and previous episode resolution, and transcode capability info

package api

import (
	"database/sql"
	"net/http"
	"slices"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type userPreferences struct {
	AutoplayNext             bool   `json:"autoplay_next"`
	AutoplayCountdownSeconds int    `json:"autoplay_countdown_seconds"`
	AutoSkipIntro            bool   `json:"auto_skip_intro"`
	SubtitleSize             string `json:"subtitle_size"`
	SubtitleColor            string `json:"subtitle_color"`
	SubtitleBackground       string `json:"subtitle_background"`
}

// Named choices rather than free values, so every client can map each one to something that looks the same, and the first of each list is the default
var (
	subtitleSizes       = []string{"medium", "small", "large", "extra_large"}
	subtitleColors      = []string{"white", "yellow", "cyan", "green"}
	subtitleBackgrounds = []string{"translucent", "outline", "solid"}
)

// Unknown stored values fall back to the default, so a choice a later version drops never breaks an older client
func subtitleChoice(stored string, choices []string) string {
	if slices.Contains(choices, stored) {
		return stored
	}
	return choices[0]
}

func (s *Server) getUserPreferences(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	prefs, err := s.loadUserPreferences(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load preferences"})
		return
	}
	c.JSON(http.StatusOK, prefs)
}

func (s *Server) loadUserPreferences(userID uuid.UUID) (userPreferences, error) {
	var prefs userPreferences
	var countdown sql.NullInt32
	var autoplay, autoSkip sql.NullBool
	var size, color, background string
	err := s.db.QueryRow(`
		SELECT autoplay_next, autoplay_countdown_seconds, auto_skip_intro, subtitle_size, subtitle_color, subtitle_background
		FROM users WHERE id = $1
	`, userID).Scan(&autoplay, &countdown, &autoSkip, &size, &color, &background)
	if err != nil {
		return prefs, err
	}
	prefs.SubtitleSize = subtitleChoice(size, subtitleSizes)
	prefs.SubtitleColor = subtitleChoice(color, subtitleColors)
	prefs.SubtitleBackground = subtitleChoice(background, subtitleBackgrounds)
	prefs.AutoplayNext = !autoplay.Valid || autoplay.Bool
	prefs.AutoplayCountdownSeconds = 10
	if countdown.Valid && countdown.Int32 > 0 {
		prefs.AutoplayCountdownSeconds = int(countdown.Int32)
	}
	prefs.AutoSkipIntro = autoSkip.Valid && autoSkip.Bool
	return prefs, nil
}

// Clamped to the 3 to 60 seconds the player settings offer, with 10 when absent
func normalizeAutoplayCountdown(seconds int) int {
	if seconds <= 0 {
		return 10
	}
	return min(max(seconds, 3), 60)
}

// Only the fields a request carries change, so two clients saving different toggles at once keep both
func (s *Server) updateUserPreferences(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		AutoplayNext             *bool   `json:"autoplay_next"`
		AutoplayCountdownSeconds *int    `json:"autoplay_countdown_seconds"`
		AutoSkipIntro            *bool   `json:"auto_skip_intro"`
		SubtitleSize             *string `json:"subtitle_size"`
		SubtitleColor            *string `json:"subtitle_color"`
		SubtitleBackground       *string `json:"subtitle_background"`
	}
	if !bindJSON(c, &req) {
		return
	}
	for _, field := range []struct {
		value   *string
		choices []string
	}{{req.SubtitleSize, subtitleSizes}, {req.SubtitleColor, subtitleColors}, {req.SubtitleBackground, subtitleBackgrounds}} {
		if field.value != nil && !slices.Contains(field.choices, *field.value) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Unknown subtitle appearance"})
			return
		}
	}
	var countdown *int
	if req.AutoplayCountdownSeconds != nil {
		normalized := normalizeAutoplayCountdown(*req.AutoplayCountdownSeconds)
		countdown = &normalized
	}

	_, err := s.db.Exec(`
		UPDATE users SET autoplay_next = COALESCE($2, autoplay_next),
		    autoplay_countdown_seconds = COALESCE($3, autoplay_countdown_seconds),
		    auto_skip_intro = COALESCE($4, auto_skip_intro),
		    subtitle_size = COALESCE($5, subtitle_size),
		    subtitle_color = COALESCE($6, subtitle_color),
		    subtitle_background = COALESCE($7, subtitle_background), updated_at = NOW()
		WHERE id = $1
	`, userID, req.AutoplayNext, countdown, req.AutoSkipIntro, req.SubtitleSize, req.SubtitleColor, req.SubtitleBackground)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save preferences"})
		return
	}
	prefs, err := s.loadUserPreferences(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load preferences"})
		return
	}
	c.JSON(http.StatusOK, prefs)
}

func (s *Server) getNextPlayable(c *gin.Context) {
	s.getAdjacentPlayable(c, "next")
}

func (s *Server) getPrevPlayable(c *gin.Context) {
	s.getAdjacentPlayable(c, "prev")
}

// Episode fields stay empty for a film part, and part fields are zero for an episode kept in one file
type adjacentPlayable struct {
	MediaFileID   string  `json:"media_file_id"`
	MediaID       string  `json:"media_id"`
	EpisodeID     string  `json:"episode_id"`
	SeriesMediaID string  `json:"series_media_id"`
	SeasonNumber  int     `json:"season_number"`
	EpisodeNumber int     `json:"episode_number"`
	PartNumber    int     `json:"part_number,omitempty"`
	PartCount     int     `json:"part_count,omitempty"`
	Title         *string `json:"title"`
	StillURL      *string `json:"still_url"`
}

// Neighbors cross season boundaries, and a multi-part film steps between its parts
func (s *Server) getAdjacentPlayable(c *gin.Context, key string) {
	fileID, err := uuid.Parse(c.Param("media_file_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}
	// Neighbors share the library and certification of the file asked about, so one check covers both
	if !s.requestCanAccessMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	if s.respondEpisodePart(c, key, fileID) {
		return
	}

	var newestFirst bool
	if err := s.db.QueryRow(`SELECT `+newestFirstSQL+` FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE mf.id = $1`, fileID).Scan(&newestFirst); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not resolve episode"})
		return
	}
	descending := newestFirst != (key == "prev")
	after, direction := episodeOrder(descending)
	_, backwards := episodeOrder(!descending)

	var seriesMediaID uuid.UUID
	var seasonNumber, episodeNumber int
	// One file can carry several episodes, so each direction anchors on the last one it reaches
	err = s.db.QueryRow(`
		SELECT tvs.media_id, ts.season_number, te.episode_number
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tvs ON ts.series_id = tvs.id
		WHERE `+episodeOfFileSQL("$1")+`
		ORDER BY ts.season_number `+backwards+`, te.episode_number `+backwards+`
		LIMIT 1
	`, fileID).Scan(&seriesMediaID, &seasonNumber, &episodeNumber)
	if err == sql.ErrNoRows {
		s.respondAdjacentPart(c, key, fileID)
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not resolve episode"})
		return
	}

	var episode adjacentPlayable
	var mediaFileID sql.NullString
	var title, stillURL sql.NullString
	err = s.db.QueryRow(`
		SELECT te.id, CAST(te.media_file_id AS TEXT), ts.season_number, te.episode_number, te.title, te.still_url
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tvs ON ts.series_id = tvs.id
		JOIN media_files mf ON mf.id = te.media_file_id
		WHERE tvs.media_id = $1
		  AND te.media_file_id <> $4
		  AND mf.missing_since IS NULL
		  AND (ts.season_number, te.episode_number) `+after+` ($2, $3)
		ORDER BY ts.season_number `+direction+`, te.episode_number `+direction+`
		LIMIT 1
	`, seriesMediaID, seasonNumber, episodeNumber, fileID).Scan(
		&episode.EpisodeID, &mediaFileID, &episode.SeasonNumber, &episode.EpisodeNumber, &title, &stillURL,
	)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusOK, gin.H{key: nil})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not resolve " + key + " episode"})
		return
	}

	episode.MediaID = seriesMediaID.String()
	episode.SeriesMediaID = seriesMediaID.String()
	if mediaFileID.Valid {
		episode.MediaFileID = mediaFileID.String
	}
	if title.Valid {
		episode.Title = &title.String
	}
	if stillURL.Valid {
		episode.StillURL = &stillURL.String
	}

	c.JSON(http.StatusOK, gin.H{key: episode})
}

// Single-file movies and anything that is no film have no neighbor and answer null
func (s *Server) respondAdjacentPart(c *gin.Context, key string, fileID uuid.UUID) {
	var mediaID uuid.UUID
	var mediaType, filePath string
	var disc, track int
	err := s.db.QueryRow(`
		SELECT mf.media_id, m.media_type, COALESCE(mf.disc_number, 1), COALESCE(mf.track_number, 9999), mf.file_path
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE mf.id = $1
	`, fileID).Scan(&mediaID, &mediaType, &disc, &track, &filePath)
	if err != nil || !mediatype.IsFilm(mediaType) {
		c.JSON(http.StatusOK, gin.H{key: nil})
		return
	}

	compare, order := ">", "ASC"
	if key == "prev" {
		compare, order = "<", "DESC"
	}

	var part adjacentPlayable
	var title sql.NullString
	err = s.db.QueryRow(`
		SELECT CAST(mf.id AS TEXT), mf.title, COALESCE(mf.track_number, 1),
		       (SELECT COUNT(*) FROM media_files p WHERE p.media_id = mf.media_id AND p.missing_since IS NULL)
		FROM media_files mf
		WHERE mf.media_id = $1
		  AND mf.missing_since IS NULL
		  AND `+mediatype.PartOrderTuple("mf")+compare+`($2, $3, $4)
		ORDER BY COALESCE(mf.disc_number, 1) `+order+`, COALESCE(mf.track_number, 9999) `+order+`, mf.file_path `+order+`
		LIMIT 1
	`, mediaID, disc, track, filePath).Scan(&part.MediaFileID, &title, &part.PartNumber, &part.PartCount)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusOK, gin.H{key: nil})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not resolve " + key + " part"})
		return
	}

	part.MediaID = mediaID.String()
	if title.Valid && title.String != "" {
		part.Title = &title.String
	}
	c.JSON(http.StatusOK, gin.H{key: part})
}

func (s *Server) getTranscodeCapabilities(c *gin.Context) {
	caps := s.transcoder.Capabilities()
	c.JSON(http.StatusOK, gin.H{
		"backend":   string(caps.Selected),
		"summary":   caps.Summary(),
		"available": caps.Availability(),
		"reasons":   caps.Reasons(),
		"devices":   caps.DeviceSummaries(),
	})
}
