// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The rule that decides where a series continues, shared by Continue watching and the per-series resume endpoint

package api

import (
	"database/sql"
	"net/http"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Libraries of a plugin can ask for their newest videos on top, with m aliasing media
const newestFirstSQL = `COALESCE((SELECT nl.newest_first FROM libraries nl WHERE nl.id = m.library_id), FALSE)`

// Operator and direction that lead from one episode to the next one on the list
func episodeOrder(newestFirst bool) (after, direction string) {
	if newestFirst {
		return "<", "DESC"
	}
	return ">", "ASC"
}

// Two whole queries rather than one computed direction, because only a plain column order can use the episode index
func nextUnwatchedFileSQL(newestFirst, seriesMedia, anchorFile, userArg, gate string) string {
	return `CASE WHEN ` + newestFirst + `
		THEN (` + nextUnwatchedEpisodeSQL("te.media_file_id", seriesMedia, anchorFile, userArg, gate, true) + `)
		ELSE (` + nextUnwatchedEpisodeSQL("te.media_file_id", seriesMedia, anchorFile, userArg, gate, false) + `) END`
}

func nextUnwatchedEpisodeSQL(columns, seriesMedia, anchorFile, userArg, gate string, newestFirst bool) string {
	after, direction := episodeOrder(newestFirst)
	_, backwards := episodeOrder(!newestFirst)
	return `
			SELECT ` + columns + `
			FROM tv_episodes te
			JOIN tv_seasons ts ON te.season_id = ts.id
			JOIN tv_series tvs ON ts.series_id = tvs.id
			LEFT JOIN media_files mf2 ON mf2.id = te.media_file_id
			WHERE ` + gate + `
			  AND tvs.media_id = ` + seriesMedia + `
			  AND te.media_file_id IS NOT NULL
			  AND mf2.missing_since IS NULL
			  AND (ts.season_number, te.episode_number) ` + after + ` (
				  SELECT ts0.season_number, te0.episode_number
				  FROM tv_episodes te0
				  JOIN tv_seasons ts0 ON te0.season_id = ts0.id
				  WHERE te0.media_file_id = ` + anchorFile + `
				     OR te0.id = (SELECT tp0.episode_id FROM tv_episode_parts tp0 WHERE tp0.media_file_id = ` + anchorFile + `)
				  ORDER BY ts0.season_number ` + backwards + `, te0.episode_number ` + backwards + `
				  LIMIT 1
			  )
			  AND NOT EXISTS (
				  SELECT 1 FROM playback_state ps2
				  WHERE ps2.media_file_id = te.media_file_id
				    AND ps2.user_id = ` + userArg + `
				    AND ps2.watched = true
			  )
			ORDER BY ts.season_number ` + direction + `, te.episode_number ` + direction + `
			LIMIT 1`
}

// Clients read the "status" values, and "completed" carries null in every episode field
type seriesResumeResponse struct {
	SeriesMediaID   string   `json:"series_media_id"`
	Status          string   `json:"status"`
	MediaFileID     *string  `json:"media_file_id"`
	EpisodeID       *string  `json:"episode_id"`
	SeasonNumber    *int     `json:"season_number"`
	EpisodeNumber   *int     `json:"episode_number"`
	EpisodeTitle    *string  `json:"episode_title"`
	StillURL        *string  `json:"still_url"`
	PositionSeconds float64  `json:"position_seconds"`
	DurationSeconds *float64 `json:"duration_seconds"`
	ProgressPercent float64  `json:"progress_percent"`
}

const (
	resumeStatusStart     = "start"
	resumeStatusResume    = "resume"
	resumeStatusCompleted = "completed"
)

type resumeEpisode struct {
	fileID    string
	episodeID string
	season    int
	episode   int
	title     sql.NullString
	stillURL  sql.NullString
	duration  sql.NullInt32
	position  float64
}

// Every branch below selects these eight values in this order
func scanResumeEpisode(row *sql.Row) (resumeEpisode, error) {
	var ep resumeEpisode
	err := row.Scan(&ep.fileID, &ep.episodeID, &ep.season, &ep.episode,
		&ep.title, &ep.stillURL, &ep.duration, &ep.position)
	return ep, err
}

func (ep resumeEpisode) response(mediaID uuid.UUID, status string) seriesResumeResponse {
	resp := seriesResumeResponse{
		SeriesMediaID:   mediaID.String(),
		Status:          status,
		MediaFileID:     &ep.fileID,
		EpisodeID:       &ep.episodeID,
		SeasonNumber:    &ep.season,
		EpisodeNumber:   &ep.episode,
		PositionSeconds: ep.position,
	}
	if ep.title.Valid && ep.title.String != "" {
		resp.EpisodeTitle = &ep.title.String
	}
	if ep.stillURL.Valid && ep.stillURL.String != "" {
		resp.StillURL = &ep.stillURL.String
	}
	if ep.duration.Valid && ep.duration.Int32 > 0 {
		duration := float64(ep.duration.Int32)
		resp.DurationSeconds = &duration
		resp.ProgressPercent = progressPercent(ep.position, duration)
	}
	return resp
}

// The rule lives on the server alone, because a client that resolves it itself disagrees with Continue watching
func (s *Server) getSeriesResume(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	var mediaType string
	var newestFirst bool
	if err := s.db.QueryRow(`SELECT m.media_type, `+newestFirstSQL+` FROM media m WHERE m.id = $1`, mediaID).Scan(&mediaType, &newestFirst); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if !mediatype.IsSeries(mediaType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Media is not a series"})
		return
	}

	anchor, watched, err := s.seriesAnchorEpisode(userID, mediaID)
	switch {
	case err == sql.ErrNoRows:
		first, err := s.firstPlayableEpisode(userID, mediaID, newestFirst)
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"error": "No playable episode"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		c.JSON(http.StatusOK, first.response(mediaID, resumeStatusStart))
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
	case !watched:
		c.JSON(http.StatusOK, anchor.response(mediaID, resumeStatusResume))
	default:
		next, err := s.nextUnwatchedEpisode(userID, mediaID, anchor.fileID, newestFirst)
		if err == sql.ErrNoRows {
			c.JSON(http.StatusOK, seriesResumeResponse{
				SeriesMediaID: mediaID.String(),
				Status:        resumeStatusCompleted,
			})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		c.JSON(http.StatusOK, next.response(mediaID, resumeStatusResume))
	}
}

// Reports below the resume threshold never set last_played_at and anchor nothing. Multi-episode files take the lowest episode
func (s *Server) seriesAnchorEpisode(userID, mediaID uuid.UUID) (resumeEpisode, bool, error) {
	var ep resumeEpisode
	var watched bool
	// The left join keeps the planner on the episodes of the series. An inner join lets it start from every state of the account
	err := s.db.QueryRow(`
		SELECT played.media_file_id, played.episode_id, played.season_number, played.episode_number,
		       played.title, played.still_url, played.duration_seconds, played.position, played.watched
		FROM (
			SELECT CAST(mf.id AS TEXT) AS media_file_id, CAST(te.id AS TEXT) AS episode_id, ts.season_number, te.episode_number,
			       te.title, te.still_url, mf.duration_seconds,
			       COALESCE(`+s.resumePositionExpr("ps", "m", "mf")+`, 0) AS position, ps.watched, ps.last_played_at
			FROM media m
			JOIN media_files mf ON mf.media_id = m.id`+episodeOfFileJoin+`
			LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
			WHERE m.id = $2 AND mf.missing_since IS NULL
			ORDER BY ps.last_played_at DESC NULLS LAST, ts.season_number, te.episode_number
			LIMIT 1
		) played
		WHERE played.last_played_at IS NOT NULL
	`, userID, mediaID).Scan(&ep.fileID, &ep.episodeID, &ep.season, &ep.episode,
		&ep.title, &ep.stillURL, &ep.duration, &ep.position, &watched)
	return ep, watched, err
}

func (s *Server) firstPlayableEpisode(userID, mediaID uuid.UUID, newestFirst bool) (resumeEpisode, error) {
	_, direction := episodeOrder(newestFirst)
	return scanResumeEpisode(s.db.QueryRow(`
		SELECT CAST(te.media_file_id AS TEXT), CAST(te.id AS TEXT), ts.season_number, te.episode_number,
		       te.title, te.still_url, mf.duration_seconds,
		       COALESCE(`+s.resumePositionExpr("ps", "m", "mf")+`, 0)
		FROM tv_episodes te
		JOIN tv_seasons ts ON ts.id = te.season_id
		JOIN tv_series tvs ON tvs.id = ts.series_id
		JOIN media_files mf ON mf.id = te.media_file_id
		JOIN media m ON m.id = tvs.media_id
		LEFT JOIN playback_state ps ON ps.media_file_id = te.media_file_id AND ps.user_id = $1
		WHERE tvs.media_id = $2
		  AND mf.missing_since IS NULL
		ORDER BY ts.season_number `+direction+`, te.episode_number `+direction+`
		LIMIT 1
	`, userID, mediaID))
}

func (s *Server) nextUnwatchedEpisode(userID, mediaID uuid.UUID, anchorFileID string, newestFirst bool) (resumeEpisode, error) {
	part, err := scanResumeEpisode(s.db.QueryRow(`
		SELECT CAST(mf.id AS TEXT), CAST(te.id AS TEXT), ts.season_number, te.episode_number,
		       te.title, te.still_url, mf.duration_seconds,
		       COALESCE(`+s.resumePositionExpr("ps", "m", "mf")+`, 0)
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id`+episodeOfFileJoin+`
		LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
		WHERE mf.id = (`+nextEpisodePartSQL("$2", "$1", "TRUE")+`)
	`, userID, anchorFileID))
	if err != sql.ErrNoRows {
		return part, err
	}
	return scanResumeEpisode(s.db.QueryRow(`
		SELECT CAST(next.media_file_id AS TEXT), CAST(next.episode_id AS TEXT), next.season_number, next.episode_number,
		       next.title, next.still_url, next.duration_seconds,
		       COALESCE(`+s.resumePositionExpr("ps", "m", "mf")+`, 0)
		FROM (`+nextUnwatchedEpisodeSQL(
		`te.media_file_id, te.id AS episode_id, ts.season_number, te.episode_number,
			 te.title, te.still_url, mf2.duration_seconds`,
		"$2", "$3", "$1", "TRUE", newestFirst)+`) next
		JOIN media_files mf ON mf.id = next.media_file_id
		JOIN media m ON m.id = mf.media_id
		LEFT JOIN playback_state ps ON ps.media_file_id = next.media_file_id AND ps.user_id = $1
	`, userID, mediaID, anchorFileID))
}
