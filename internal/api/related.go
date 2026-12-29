// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The "More like this" row, which scores every title sharing something with the viewed one instead of listing a genre by rating

package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Weights relative to keyword overlap at 1.0
const (
	relatedGenreWeight = 0.6
	relatedCastWeight  = 0.4
	relatedCertWeight  = 0.8
	relatedYearWeight  = 0.8
)

// One or two shared faces say something and a shared studio roster does not, so cast overlap stops counting here
const relatedCastCap = 3

// Only the seed's top-billed cast is compared, which keeps a walk-on part in a hundred films out of the join
const relatedCastDepth = 10

// Years of release date and of age certification over which the proximity terms fade to nothing
const (
	relatedYearSpan = 25.0
	relatedCertSpan = 12.0
)

const (
	relatedDefaultLimit = 12
	relatedMaxLimit     = 50
)

// Descriptors weigh the natural log of 1 + N/df. Both scans spell out the seed's list, or the outer one plans a full link-table pass
func relatedOverlapCTE(name, link, column string) string {
	return fmt.Sprintf(`%[1]s AS (
		SELECT link.media_id, SUM(weights.weight) AS score
		FROM (
			SELECT %[3]s, ln(1 + (SELECT n FROM corpus) / COUNT(*)) AS weight
			FROM %[2]s
			WHERE %[3]s IN (SELECT %[3]s FROM %[2]s WHERE media_id = $1)
			GROUP BY %[3]s
		) weights
		JOIN %[2]s link ON link.%[3]s = weights.%[3]s
		WHERE link.%[3]s IN (SELECT %[3]s FROM %[2]s WHERE media_id = $1)
		GROUP BY link.media_id
	)`, name, link, column)
}

// Films and series recommend each other, while music and audiobooks only recommend their own kind
func relatedFamilySQL(mediaType string) string {
	switch {
	case mediatype.IsMusic(mediaType):
		return "('music')"
	case mediatype.IsAudiobook(mediaType):
		return "('audiobook')"
	default:
		return mediatype.VisualSQL
	}
}

// Rating only breaks ties in the ORDER BY, so the row can never collapse into a global leaderboard
func relatedScoreExpr() string {
	d := database.SQLDialect()
	return fmt.Sprintf(`(
		COALESCE(kw.score, 0)
		+ %[1]g * COALESCE(gn.score, 0)
		+ %[2]g * LEAST(COALESCE(ca.score, 0), %[3]d)
		+ %[4]g * COALESCE(GREATEST(0, 1 - CAST(ABS(%[8]s - %[9]s) AS DOUBLE PRECISION) / %[5]g), 0)
		+ %[6]g * COALESCE(GREATEST(0, 1 - CAST(ABS(m.certification_age - seed.certification_age) AS DOUBLE PRECISION) / %[7]g), 0)
	)`, relatedGenreWeight, relatedCastWeight, relatedCastCap,
		relatedYearWeight, relatedYearSpan, relatedCertWeight, relatedCertSpan,
		d.Year("m.release_date"), d.Year("seed.release_date"))
}

// Ends on its WHERE clause with the seed at $1 and yields only ids and ordering values, keeping whole rows out of the joins
func relatedRankingQuery(mediaType string) string {
	return fmt.Sprintf(`
		WITH seed AS (
			SELECT release_date, certification_age FROM media WHERE id = $1
		),
		corpus AS (
			SELECT CAST(GREATEST(COUNT(*), 1) AS DOUBLE PRECISION) AS n FROM media
		),
		%s,
		%s,
		cast_overlap AS (
			SELECT mc.media_id, CAST(COUNT(*) AS DOUBLE PRECISION) AS score
			FROM media_cast mc
			WHERE mc.person_id IN (
				SELECT person_id FROM media_cast WHERE media_id = $1
				ORDER BY cast_order LIMIT %d
			)
			GROUP BY mc.media_id
		)
		SELECT m.id, %s AS score, m.rating_average AS rating
		FROM media m
		CROSS JOIN seed
		LEFT JOIN keyword_overlap kw ON kw.media_id = m.id
		LEFT JOIN genre_overlap gn ON gn.media_id = m.id
		LEFT JOIN cast_overlap ca ON ca.media_id = m.id
		WHERE m.id <> $1
		  AND COALESCE(kw.media_id, gn.media_id, ca.media_id) IS NOT NULL
		  AND m.media_type IN %s
		  AND (
		      m.media_type NOT IN %s
		      OR EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = m.id)
		  )`,
		relatedOverlapCTE("keyword_overlap", "media_keywords", "keyword_id"),
		relatedOverlapCTE("genre_overlap", "media_genres", "genre_id"),
		relatedCastDepth,
		relatedScoreExpr(),
		relatedFamilySQL(mediaType),
		mediatype.AudioSQL)
}

// Best first, in the shape of the media listing so a client reuses its grid loader
func (s *Server) getRelatedMedia(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(relatedDefaultLimit)))
	if limit <= 0 {
		limit = relatedDefaultLimit
	}
	if limit > relatedMaxLimit {
		limit = relatedMaxLimit
	}

	var mediaType string
	if err := s.db.QueryRow(`SELECT media_type FROM media WHERE id = $1`, mediaID).Scan(&mediaType); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}

	ranking := relatedRankingQuery(mediaType)
	args := []any{mediaID}
	ranking, args = s.appendContentFilters(c, ranking, args, defaultMediaCols)
	ranking += fmt.Sprintf(`
		ORDER BY score DESC, rating DESC NULLS LAST, m.id
		LIMIT $%d`, len(args)+1)
	args = append(args, limit)

	query := fmt.Sprintf(`
		WITH ranked AS (%s)
		SELECT %s
		FROM media m
		JOIN ranked ON ranked.id = m.id
		ORDER BY ranked.score DESC, ranked.rating DESC NULLS LAST, m.id
	`, ranking, mediaSelectColumns)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query related media"})
		return
	}
	defer rows.Close()

	related := []models.Media{}
	for rows.Next() {
		m, err := scanMediaRow(rows)
		if err != nil {
			continue
		}
		related = append(related, m)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query related media"})
		return
	}

	c.JSON(http.StatusOK, MediaListResponse{
		Media: related,
		Total: len(related),
		Page:  1,
		Limit: limit,
	})
}
