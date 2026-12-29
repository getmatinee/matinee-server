// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// SQL for episodes that are split across files, where tv_episodes names the first file and tv_episode_parts the ones that follow

package api

import (
	"database/sql"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Matches the episode row aliased te of a file, whichever part of the episode the file is
func episodeOfFileSQL(file string) string {
	return `(te.media_file_id = ` + file + ` OR te.id = (SELECT tp.episode_id FROM tv_episode_parts tp WHERE tp.media_file_id = ` + file + `))`
}

// One column of te or ts for the episode in a file, the lowest one when the file holds several, and NULL for anything else
func episodeColumnSQL(file, col string) string {
	return `(SELECT ` + col + `
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		WHERE ` + episodeOfFileSQL(file) + `
		ORDER BY ts.season_number, te.episode_number
		LIMIT 1)`
}

// One row per file with its episode as te and ts, the lowest one when the file holds several
const episodeOfFileJoin = `
	LEFT JOIN tv_episode_parts tp ON tp.media_file_id = mf.id
	JOIN tv_episodes te ON te.id = COALESCE(tp.episode_id, (
		SELECT te1.id FROM tv_episodes te1 JOIN tv_seasons ts1 ON ts1.id = te1.season_id
		WHERE te1.media_file_id = mf.id ORDER BY ts1.season_number, te1.episode_number LIMIT 1))
	JOIN tv_seasons ts ON ts.id = te.season_id`

const hasEpisodeSQL = `(EXISTS (SELECT 1 FROM tv_episodes hte WHERE hte.media_file_id = mf.id)
	OR EXISTS (SELECT 1 FROM tv_episode_parts htp WHERE htp.media_file_id = mf.id))`

// The part that follows file in the same episode, as a scalar subquery
func nextEpisodePartSQL(file, userArg, gate string) string {
	return `
		SELECT np.media_file_id
		FROM tv_episode_parts np
		JOIN media_files npf ON npf.id = np.media_file_id AND npf.missing_since IS NULL
		WHERE ` + gate + `
		  AND np.episode_id = COALESCE(
			(SELECT ep1.episode_id FROM tv_episode_parts ep1 WHERE ep1.media_file_id = ` + file + `),
			(SELECT te1.id FROM tv_episodes te1 JOIN tv_seasons ts1 ON ts1.id = te1.season_id
			 WHERE te1.media_file_id = ` + file + ` ORDER BY ts1.season_number DESC, te1.episode_number DESC LIMIT 1))
		  AND np.part_number > COALESCE((SELECT ep2.part_number FROM tv_episode_parts ep2 WHERE ep2.media_file_id = ` + file + `), 1)
		  AND NOT EXISTS (
			SELECT 1 FROM playback_state nps
			WHERE nps.media_file_id = np.media_file_id AND nps.user_id = ` + userArg + ` AND nps.watched = TRUE
		  )
		ORDER BY np.part_number
		LIMIT 1`
}

// Answers with the part before or after a file of a split episode, and reports false when the neighbor is another episode
func (s *Server) respondEpisodePart(c *gin.Context, key string, fileID uuid.UUID) bool {
	// The first part has no row of its own, so it stands in as part 1
	const parts = `
		SELECT te.id AS episode_id, te.media_file_id AS file_id, 1 AS part_number FROM tv_episodes te WHERE te.id = $2
		UNION ALL
		SELECT tp.episode_id, tp.media_file_id, tp.part_number FROM tv_episode_parts tp WHERE tp.episode_id = $2`
	var episodeID uuid.UUID
	var number int
	err := s.db.QueryRow(`SELECT episode_id, part_number FROM tv_episode_parts WHERE media_file_id = $1`, fileID).Scan(&episodeID, &number)
	if err == sql.ErrNoRows && key == "next" {
		number = 1
		err = s.db.QueryRow(`SELECT te.id FROM tv_episodes te WHERE te.media_file_id = $1
			AND EXISTS (SELECT 1 FROM tv_episode_parts tp WHERE tp.episode_id = te.id)`, fileID).Scan(&episodeID)
	}
	if err != nil {
		return false
	}
	compare, order := ">", "ASC"
	if key == "prev" {
		compare, order = "<", "DESC"
	}
	var part adjacentPlayable
	var title, stillURL sql.NullString
	err = s.db.QueryRow(`
		SELECT CAST(p.file_id AS TEXT), p.part_number, CAST(e.id AS TEXT), CAST(tvs.media_id AS TEXT), ts.season_number, e.episode_number, e.title, e.still_url,
		       (SELECT COUNT(*) + 1 FROM tv_episode_parts cp WHERE cp.episode_id = e.id)
		FROM (`+parts+`) p
		JOIN media_files mf ON mf.id = p.file_id AND mf.missing_since IS NULL
		JOIN tv_episodes e ON e.id = p.episode_id
		JOIN tv_seasons ts ON ts.id = e.season_id
		JOIN tv_series tvs ON tvs.id = ts.series_id
		WHERE p.part_number `+compare+` $1
		ORDER BY p.part_number `+order+`
		LIMIT 1
	`, number, episodeID).Scan(&part.MediaFileID, &part.PartNumber, &part.EpisodeID, &part.MediaID, &part.SeasonNumber, &part.EpisodeNumber, &title, &stillURL, &part.PartCount)
	if err != nil {
		return false
	}
	part.SeriesMediaID = part.MediaID
	if title.Valid {
		part.Title = &title.String
	}
	if stillURL.Valid {
		part.StillURL = &stillURL.String
	}
	c.JSON(http.StatusOK, gin.H{key: part})
	return true
}
