// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin metadata review queue of unmatched, partial or pending media, with retries of the automatic fetch

package api

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type metadataReviewItem struct {
	ID                  uuid.UUID  `json:"id"`
	Title               string     `json:"title"`
	MediaType           string     `json:"media_type"`
	LibraryID           *uuid.UUID `json:"library_id"`
	LibraryName         *string    `json:"library_name"`
	MetadataStatus      string     `json:"metadata_status"`
	MetadataAttemptedAt *time.Time `json:"metadata_attempted_at"`
	PosterURL           *string    `json:"poster_url"`
	HasPoster           bool       `json:"has_poster"`
	HasOverview         bool       `json:"has_overview"`
	FilePath            *string    `json:"file_path"`
	TMDBID              *int       `json:"tmdb_id"`
	TVDBID              *int       `json:"tvdb_id"`
	ReleaseDate         *time.Time `json:"release_date"`
	MetadataLocked      bool       `json:"metadata_locked"`
	Artist              string     `json:"artist,omitempty"`
	SourceTitle         string     `json:"source_title,omitempty"`
	SourceYear          *int       `json:"source_year,omitempty"`
	Conflict            string     `json:"conflict,omitempty"`
	scannerName         string
	imdbID              string
}

var reviewStatuses = []string{"unmatched", "partial", "pending"}

const metadataReviewPageLimit = 200

func reviewMediaTypes(param string) []string {
	switch param {
	case "movie":
		return []string{"movie"}
	case "tv", "tv_series":
		return []string{"tv_series"}
	case "documentary":
		return []string{"documentary", "documentary_series"}
	case "music":
		return []string{"music"}
	case "audiobook":
		return []string{"audiobook"}
	case "":
		return mediatype.AllTypes()
	default:
		return nil
	}
}

var metadataReviewSelect = `
	SELECT m.id, m.title, m.media_type, m.library_id, l.name,
	       m.metadata_status, m.metadata_attempted_at,
	       m.poster_url,
	       (m.overview IS NOT NULL AND m.overview != ''),
	       m.tmdb_id, m.tvdb_id, m.release_date, COALESCE(l.scanner, ''), COALESCE(m.imdb_id, ''),
	       m.metadata_locked, COALESCE(m.album_artist, ''),
	       COALESCE(ts.root_path, (
	           SELECT mf.file_path FROM media_files mf
	           WHERE mf.media_id = m.id ORDER BY ` + mediatype.PartOrderBy("mf") + ` LIMIT 1
	       ))
	FROM media m
	LEFT JOIN libraries l ON l.id = m.library_id
	LEFT JOIN tv_series ts ON ts.media_id = m.id
`

func scanMetadataReviewItem(scanner interface{ Scan(dest ...any) error }) (metadataReviewItem, error) {
	var item metadataReviewItem
	var libraryID sql.NullString
	var libraryName, posterURL, filePath sql.NullString
	var attemptedAt, releaseDate sql.NullTime
	var tmdbID, tvdbID sql.NullInt32

	err := scanner.Scan(
		&item.ID, &item.Title, &item.MediaType, &libraryID, &libraryName,
		&item.MetadataStatus, &attemptedAt,
		&posterURL, &item.HasOverview,
		&tmdbID, &tvdbID, &releaseDate, &item.scannerName, &item.imdbID,
		&item.MetadataLocked, &item.Artist,
		&filePath,
	)
	if err != nil {
		return item, err
	}
	if libraryID.Valid {
		if id, parseErr := uuid.Parse(libraryID.String); parseErr == nil {
			item.LibraryID = &id
		}
	}
	if libraryName.Valid {
		item.LibraryName = &libraryName.String
	}
	if attemptedAt.Valid {
		item.MetadataAttemptedAt = &attemptedAt.Time
	}
	if posterURL.Valid && posterURL.String != "" {
		item.PosterURL = &posterURL.String
		item.HasPoster = true
	}
	if filePath.Valid && filePath.String != "" {
		item.FilePath = &filePath.String
	}
	if tmdbID.Valid {
		v := int(tmdbID.Int32)
		item.TMDBID = &v
	}
	if tvdbID.Valid {
		v := int(tvdbID.Int32)
		item.TVDBID = &v
	}
	if releaseDate.Valid {
		item.ReleaseDate = &releaseDate.Time
	}
	return item, nil
}

func (s *Server) loadMetadataReviewItem(mediaID uuid.UUID) (metadataReviewItem, error) {
	row := s.db.QueryRow(metadataReviewSelect+` WHERE m.id = $1`, mediaID)
	return scanMetadataReviewItem(row)
}

func (s *Server) listMetadataReview(c *gin.Context) {
	statuses := reviewStatuses
	if status := strings.TrimSpace(c.Query("status")); status != "" {
		valid := slices.Contains(reviewStatuses, status)
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Status must be one of: unmatched, partial, pending"})
			return
		}
		statuses = []string{status}
	}

	mediaTypes := reviewMediaTypes(strings.TrimSpace(c.Query("type")))
	if mediaTypes == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Type must be movie, tv, documentary, music or audiobook"})
		return
	}

	window := pageQuery(c, 50)
	window.limit = min(window.limit, metadataReviewPageLimit)

	if view := c.Query("view"); view != "" {
		if view != "sources" && view != "conflicts" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid review view"})
			return
		}
		s.reviewSourceMatches(c, mediaTypes, view == "conflicts", window)
		return
	}

	var total int
	if err := s.db.QueryRow(`
		SELECT COUNT(*) FROM media m
		WHERE m.metadata_status IN `+database.In(1, len(statuses))+` AND m.media_type IN `+database.In(1+len(statuses), len(mediaTypes)),
		database.Expand(database.Expand([]any{}, statuses), mediaTypes)...).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	counts := gin.H{"unmatched": 0, "partial": 0, "pending": 0}
	countRows, err := s.db.Query(`
		SELECT m.metadata_status, COUNT(*) FROM media m
		WHERE m.metadata_status IN `+database.In(1, len(reviewStatuses))+` AND m.media_type IN `+database.In(1+len(reviewStatuses), len(mediaTypes))+`
		GROUP BY m.metadata_status
	`, database.Expand(database.Expand([]any{}, reviewStatuses), mediaTypes)...)
	if err == nil {
		defer countRows.Close()
		for countRows.Next() {
			var status string
			var count int
			if countRows.Scan(&status, &count) == nil {
				counts[status] = count
			}
		}
		_ = countRows.Err()
	}

	listArgs := database.Expand(database.Expand([]any{}, statuses), mediaTypes)
	rows, err := s.db.Query(metadataReviewSelect+`
		WHERE m.metadata_status IN `+database.In(1, len(statuses))+` AND m.media_type IN `+database.In(1+len(statuses), len(mediaTypes))+`
		ORDER BY m.title, m.id
		LIMIT $`+strconv.Itoa(len(listArgs)+1)+` OFFSET $`+strconv.Itoa(len(listArgs)+2),
		append(listArgs, window.limit, window.offset())...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	items := []metadataReviewItem{}
	for rows.Next() {
		item, err := scanMetadataReviewItem(rows)
		if err != nil {
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"items":  items,
		"total":  total,
		"page":   window.page,
		"limit":  window.limit,
		"counts": counts,
	})
}

// Explicit reviews compare paths without changing grades, since localized titles may differ
func (s *Server) reviewSourceMatches(c *gin.Context, mediaTypes []string, conflicts bool, window pageWindow) {
	args := database.Expand([]any{}, mediaTypes)
	where := " WHERE m.metadata_locked = FALSE AND m.media_type IN " + database.In(1, len(args)) + " AND NOT " + inPluginLibrarySQL
	if conflicts {
		where += " AND m.metadata_status = 'matched' AND m.media_type IN " + mediatype.VisualSQL
	} else {
		id, err := uuid.Parse(c.Query("library_id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "A library is required for preview"})
			return
		}
		args = append(args, id)
		where += " AND m.library_id = $" + strconv.Itoa(len(args))
	}
	offset, limit := window.offset(), window.limit
	total := 0
	query := metadataReviewSelect + where + " ORDER BY m.title, m.id"
	ctx := c.Request.Context()
	if !conflicts {
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM media m"+where, args...).Scan(&total); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		query += " LIMIT $" + strconv.Itoa(len(args)+1) + " OFFSET $" + strconv.Itoa(len(args)+2)
		args = append(args, limit, offset)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()
	items := make([]metadataReviewItem, 0, limit)
	for rows.Next() {
		item, err := scanMetadataReviewItem(rows)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		if item.FilePath != nil {
			path := mediapath.Resolve(s.config.MediaPath, *item.FilePath)
			if path != "" {
				if mediatype.IsAlbum(item.MediaType) {
					item.SourceTitle, item.SourceYear = metadata.ParseAlbumFolderName(filepath.Base(metadata.AlbumDirForTrack(path)))
				} else {
					source := scanner.SourceTitle(&models.Library{Scanner: item.scannerName}, path, item.MediaType)
					item.SourceTitle, item.SourceYear = metadata.ParseReleaseName(source)
					ids := metadata.ProviderIDs{IMDB: item.imdbID}
					if item.TMDBID != nil {
						ids.TMDB = strconv.Itoa(*item.TMDBID)
					}
					if item.TVDBID != nil {
						ids.TVDB = strconv.Itoa(*item.TVDBID)
					}
					item.Conflict = metadata.MatchConflict(item.SourceTitle, item.SourceYear, item.Title, item.ReleaseDate, metadata.SourceIDs(path, mediatype.IsSeries(item.MediaType)), ids)
				}
			}
		}
		if conflicts {
			if item.Conflict == "" {
				continue
			}
			total++
			if total <= offset || len(items) >= limit {
				continue
			}
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": total, "page": window.page, "limit": limit})
}

// Answers with the refreshed review entry
func (s *Server) retryMetadataReviewItem(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}

	var title, mediaType string
	var libraryID sql.NullString
	var locked bool
	err = s.db.QueryRow(`
		SELECT title, media_type, CAST(library_id AS TEXT), metadata_locked FROM media WHERE id = $1
	`, mediaID).Scan(&title, &mediaType, &libraryID, &locked)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if locked {
		c.JSON(http.StatusConflict, gin.H{"error": "Metadata is locked, so unlock the item to retry automatic matching"})
		return
	}
	if !libraryID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Media has no library"})
		return
	}
	libID, err := uuid.Parse(libraryID.String)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Invalid library ID"})
		return
	}
	library, err := s.loadLibrary(libID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Library not found"})
		return
	}

	mediaPath := s.primaryMediaPath(mediaID, mediaType)
	if mediaPath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No media file path found"})
		return
	}

	fetchErr := s.jobs.RetryMediaMetadata(s.background, library, mediaID, mediaType, mediaPath, title)

	item, err := s.loadMetadataReviewItem(mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not reload media"})
		return
	}
	resp := gin.H{"item": item}
	if fetchErr != nil {
		resp["error"] = fetchErr.Error()
	}
	c.JSON(http.StatusOK, resp)
}

// One job per library, so progress shows in the regular jobs UI
func (s *Server) retryAllMetadataReview(c *gin.Context) {
	rows, err := s.db.Query(`
		SELECT DISTINCT m.library_id FROM media m
		WHERE m.library_id IS NOT NULL
		  AND m.metadata_status IN ('unmatched', 'partial', 'pending')
		  AND m.metadata_locked = FALSE
		  AND m.media_type IN ` + mediatype.AllSQL + `
	`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	var libraryIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			s.logDebug("metadata review: skipped a row that failed to scan: %v", err)
			continue
		}
		libraryIDs = append(libraryIDs, id)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	jobIDs := []uuid.UUID{}
	for _, libraryID := range libraryIDs {
		jobID := uuid.New()
		result, err := s.db.Exec(`
			INSERT INTO library_jobs (id, library_id, job_type, status)
			SELECT $1, $2, 'metadata_review_retry', 'pending'
			WHERE NOT EXISTS (
				SELECT 1 FROM library_jobs
				WHERE library_id = $2 AND job_type = 'metadata_review_retry' AND status IN ('pending', 'running')
			)
		`, jobID, libraryID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue retry job"})
			return
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			s.broadcastJobByID(jobID)
			jobIDs = append(jobIDs, jobID)
		}
	}

	c.JSON(http.StatusAccepted, gin.H{
		"message":          "Metadata retry queued",
		"job_ids":          jobIDs,
		"libraries_queued": len(jobIDs),
	})
}
