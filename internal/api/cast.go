// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Locally persisted cast with actor photos in the metadata cache, so actor pages need no provider

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var castSyncing atomic.Bool

const castSweepBatch = 200

// Under half a batch means the work ran out or the provider keeps failing. A few failed titles must not end a run that has thousands left
func castSweepContinues(processed int) bool {
	return processed >= castSweepBatch/2
}

func (s *Server) runCastSync(manual bool) {
	for castSweepContinues(s.sweepMissingCast(manual)) {
	}
	for s.fillPersonDetails(s.bgCtx()) >= castSweepBatch {
	}
	s.writeJobStamp("cast_sync")
}

// Empty means the provider was never asked, as on a title synced while online trailers were off
const trailerNeverAskedSQL = "(m.trailers IS NULL AND m.cast_sync_error IS NULL)"

// Manual sync takes every failed item regardless of its window. With trailers set, titles never asked for one are pending too
func castPendingSQL(retryHours int, manual, trailers bool) string {
	retry := "m.cast_sync_error IS NOT NULL"
	if !manual {
		retry += fmt.Sprintf(" AND m.cast_synced_at < NOW() - INTERVAL '%d hours'", retryHours)
	}
	pending := "(m.metadata_locked = FALSE AND (m.cast_synced_at IS NULL OR (" + retry + ")))"
	if trailers {
		pending += " OR " + trailerNeverAskedSQL + " OR (m.trailers IS NULL AND " + retry + ")"
	}
	return `
		SELECT m.id, m.media_type, m.tmdb_id, CAST(m.library_id AS TEXT)
		FROM media m
		WHERE m.tmdb_id IS NOT NULL
		  AND m.media_type IN ` + mediatype.VisualSQL + `
		  AND (` + pending + `)
	`
}

// Without a TMDB key nothing runs, or the whole catalogue would get an error stamp and a retry backoff
func (s *Server) sweepMissingCast(manual bool) int {
	return s.sweepPendingMedia(mediaSweep{
		pendingSQL: castPendingSQL(s.currentJobsSettings().CastSyncRetryHours, manual, s.onlineTrailers()),
		batch:      castSweepBatch,
		syncing:    &castSyncing,
		precheck: func() bool {
			return metadata.ProviderConfigured("tmdb", s.currentMetadataSettings().Providers)
		},
		sync:    s.syncSweptCast,
		onErr:   s.recordCastSyncError,
		doneLog: "cast: synced credits for %d media items",
	})
}

// Locked titles keep their cast and facts and only get the trailer, which no admin edits and no NFO carries
func (s *Server) syncSweptCast(ctx context.Context, mediaID uuid.UUID, mediaType string, tmdbID int64, libraryID string) error {
	var locked bool
	if err := s.db.QueryRowContext(ctx, `SELECT metadata_locked FROM media WHERE id = $1`, mediaID).Scan(&locked); err != nil {
		return err
	}
	if locked {
		return s.syncLockedTrailer(ctx, mediaID, mediaType, tmdbID, libraryID)
	}
	return s.syncMediaCast(ctx, mediaID, mediaType, tmdbID, libraryID)
}

func (s *Server) syncLockedTrailer(ctx context.Context, mediaID uuid.UUID, mediaType string, tmdbID int64, libraryID string) error {
	tmdb, _, err := s.tmdbForMedia(ctx, libraryID)
	if err != nil {
		return err
	}
	ext, err := tmdb.GetExtended(mediatype.IsSeries(mediaType), strconv.FormatInt(tmdbID, 10), 1)
	if err != nil {
		return err
	}
	if !ext.TrailersAsked {
		return nil
	}
	trailers := metadata.EncodeTrailers(ext.Trailers)
	if trailers == "" {
		trailers = metadata.NoTrailers
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE media SET trailers = $2, trailer_url = COALESCE(NULLIF(trailer_url, ''), $3), cast_sync_error = NULL
		WHERE id = $1 AND trailers IS NULL`, mediaID, trailers, database.NullIfBlank(ext.Trailer))
	return err
}

// TMDB answers 404 for an entry it removed or merged. Returns false when the title is locked and keeps its id
func (s *Server) requeueDeadTMDBID(ctx context.Context, mediaID uuid.UUID, tmdbID int64) bool {
	var title string
	err := s.db.QueryRowContext(ctx, `
		UPDATE media SET tmdb_id = NULL, cast_synced_at = NULL, cast_sync_error = NULL,
		       metadata_status = 'pending', metadata_attempted_at = NULL, updated_at = NOW()
		WHERE id = $1 AND tmdb_id = $2 AND metadata_locked = FALSE
		RETURNING title`, mediaID, tmdbID).Scan(&title)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logDebug("cast: dead TMDB id %d of %s not cleared: %v", tmdbID, mediaID, err)
		}
		return false
	}
	s.sweepLogf("warn", "People sync: TMDB no longer has entry %d of %s, the title is queued for a new match", tmdbID, title)
	return true
}

// Unstamped, an item whose TMDB id does not resolve would burn a request per pass forever
func (s *Server) recordCastSyncError(mediaID uuid.UUID, err error) {
	msg := err.Error()
	if len(msg) > 500 {
		msg = msg[:500]
	}
	_, _ = s.db.Exec(`UPDATE media SET cast_sync_error = $2, cast_synced_at = NOW() WHERE id = $1`, mediaID, msg)
}

// Also fills the title facts the item is still missing
func (s *Server) syncMediaCast(ctx context.Context, mediaID uuid.UUID, mediaType string, tmdbID int64, libraryID string) error {
	tmdb, settings, err := s.tmdbForMedia(ctx, libraryID)
	if err != nil {
		return err
	}

	downloadImages := settingsval.BoolDefault(settings.CastLocalImages, true)
	maxMembers := s.currentJobsSettings().CastSyncMaxMembers
	ext, err := tmdb.GetExtended(mediatype.IsSeries(mediaType), strconv.FormatInt(tmdbID, 10), maxMembers)
	if metadata.NotFound(err) && s.requeueDeadTMDBID(ctx, mediaID, tmdbID) {
		return nil
	}
	if err != nil {
		return err
	}

	profiles := make(map[int64]string, len(ext.Cast))
	for _, member := range ext.Cast {
		if member.TMDBID == 0 || strings.TrimSpace(member.Name) == "" {
			continue
		}
		if downloadImages {
			profiles[member.TMDBID] = s.ensurePersonImage(ctx, member.TMDBID, member.ProfileURL)
		} else if member.ProfileURL != nil {
			profiles[member.TMDBID] = *member.ProfileURL
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	castBefore, err := castSignature(ctx, tx, mediaID)
	if err != nil {
		return err
	}
	// People a sidecar named without a TMDB id leave with the cast that replaces them, unless another title still lists them
	if _, err := tx.Exec(`
		DELETE FROM people
		WHERE tmdb_person_id IS NULL
		  AND id IN (SELECT person_id FROM media_cast WHERE media_id = $1)
		  AND NOT EXISTS (SELECT 1 FROM media_cast other WHERE other.person_id = people.id AND other.media_id <> $1)
	`, mediaID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM media_cast WHERE media_id = $1`, mediaID); err != nil {
		return err
	}
	for _, member := range ext.Cast {
		if member.TMDBID == 0 || strings.TrimSpace(member.Name) == "" {
			continue
		}
		var personID uuid.UUID
		err := tx.QueryRow(`
			INSERT INTO people (tmdb_person_id, name, profile_path, updated_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (tmdb_person_id) DO UPDATE SET
				name = EXCLUDED.name,
				profile_path = CASE WHEN EXCLUDED.profile_path != '' THEN EXCLUDED.profile_path ELSE people.profile_path END,
				updated_at = NOW()
			RETURNING id
		`, member.TMDBID, member.Name, profiles[member.TMDBID]).Scan(&personID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO media_cast (media_id, person_id, character, cast_order)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (media_id, person_id) DO UPDATE SET character = EXCLUDED.character, cast_order = EXCLUDED.cast_order
		`, mediaID, personID, member.Character, member.Order); err != nil {
			return err
		}
	}
	filled, err := fillTitleFacts(ctx, tx, mediaID, ext)
	if err != nil {
		return err
	}
	castAfter, err := castSignature(ctx, tx, mediaID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE media SET cast_synced_at = NOW(), cast_sync_error = NULL WHERE id = $1`, mediaID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// The sidecar holds the facts and the cast, so it is written when either arrives or changes and left alone by a sync that learned nothing
	if filled || !slices.Equal(castBefore, castAfter) {
		s.rewriteNFOIfEnabled(mediaID, metadata.FillNFO)
	}
	return nil
}

// One entry per cast member in cast order, equal for two casts a sidecar would list the same way
func castSignature(ctx context.Context, tx *sql.Tx, mediaID uuid.UUID) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(p.tmdb_person_id, 0), p.name, mc.character, mc.cast_order
		FROM media_cast mc
		JOIN people p ON p.id = mc.person_id
		WHERE mc.media_id = $1
		ORDER BY mc.cast_order, p.name
	`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var signature []string
	for rows.Next() {
		var tmdbID int64
		var name, character string
		var order int
		if err := rows.Scan(&tmdbID, &name, &character, &order); err != nil {
			return nil, err
		}
		signature = append(signature, fmt.Sprintf("%d|%s|%s|%d", tmdbID, name, character, order))
	}
	return signature, rows.Err()
}

// Provider portraits arrive at 185px, so anything near this size is not one
const maxPersonImageBytes = 5 << 20

func (s *Server) ensurePersonImage(ctx context.Context, tmdbPersonID int64, imageURL *string) string {
	if imageURL == nil || *imageURL == "" {
		return ""
	}
	dir := filepath.Join(s.config.MetadataCachePath, "people")
	base := filepath.Join(dir, fmt.Sprintf("%d.jpg", tmdbPersonID))
	for _, ext := range metadata.ImageExtensions {
		stored := metadata.ImagePathWithExt(base, ext)
		if info, err := os.Stat(stored); err == nil && info.Size() > 0 {
			return stored
		}
	}
	path, err := metadata.DownloadImage(ctx, *imageURL, base, maxPersonImageBytes)
	if err != nil {
		if ctx.Err() != nil {
			return ""
		}
		msg, code, params := fsdiag.WriteAlert("write person image", base, err)
		s.alertCoded("error", msg, code, params)
		return ""
	}
	return path
}

func profileAssetURL(profilePath string) *string {
	if profilePath == "" {
		return nil
	}
	if strings.HasPrefix(profilePath, "http") {
		return &profilePath
	}
	u := "/api/assets?path=" + url.QueryEscape(profilePath)
	return &u
}

// Status endpoint and the cast_sync schedule both carry these keys. The ints count titles no sweep will pick up
func (s *Server) castProgress() (gin.H, int, int) {
	var people, mediaWithCast, pendingNew, failed, emptyCast, noTMDBID int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM people`).Scan(&people)
	_ = s.db.QueryRow(`SELECT COUNT(DISTINCT media_id) FROM media_cast`).Scan(&mediaWithCast)
	unsynced := "(m.cast_synced_at IS NULL AND m.metadata_locked = FALSE)"
	if s.onlineTrailers() {
		unsynced = "(" + unsynced + " OR " + trailerNeverAskedSQL + ")"
	}
	// Titles without a TMDB id can never be swept, so they are counted apart
	_ = s.db.QueryRow(`
		SELECT
			COUNT(*) FILTER (WHERE m.tmdb_id IS NOT NULL AND `+unsynced+` AND m.cast_sync_error IS NULL),
			COUNT(*) FILTER (WHERE m.tmdb_id IS NOT NULL AND m.cast_sync_error IS NOT NULL),
			COUNT(*) FILTER (WHERE m.tmdb_id IS NOT NULL AND m.cast_synced_at IS NOT NULL AND m.cast_sync_error IS NULL
				AND NOT EXISTS (SELECT 1 FROM media_cast mc WHERE mc.media_id = m.id)),
			COUNT(*) FILTER (WHERE m.tmdb_id IS NULL)
		FROM media m
		WHERE m.media_type IN `+mediatype.VisualSQL+`
	`).Scan(&pendingNew, &failed, &emptyCast, &noTMDBID)
	return gin.H{
		"people":          people,
		"media_with_cast": mediaWithCast,
		"media_pending":   pendingNew + failed,
		"pending_new":     pendingNew,
		"failed":          failed,
	}, emptyCast, noTMDBID
}

func (s *Server) getCastStatus(c *gin.Context) {
	status, emptyCast, noTMDBID := s.castProgress()
	var localImages int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM people WHERE profile_path != '' AND profile_path NOT LIKE 'http%'`).Scan(&localImages)
	var lastError sql.NullString
	_ = s.db.QueryRow(`
		SELECT cast_sync_error FROM media
		WHERE cast_sync_error IS NOT NULL
		ORDER BY updated_at DESC LIMIT 1
	`).Scan(&lastError)
	status["empty_cast"] = emptyCast
	status["no_tmdb_id"] = noTMDBID
	status["last_error"] = lastError.String
	status["tmdb_key_missing"] = !metadata.ProviderConfigured("tmdb", s.currentMetadataSettings().Providers)
	status["local_images"] = localImages
	status["syncing"] = castSyncing.Load()
	c.JSON(http.StatusOK, status)
}

type castEntry struct {
	PersonID   string  `json:"person_id"`
	Name       string  `json:"name"`
	Character  string  `json:"character,omitempty"`
	ProfileURL *string `json:"profile_url,omitempty"`
}

func (s *Server) getMediaCast(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}
	rows, err := s.db.Query(`
		SELECT p.id, p.name, mc.character, p.profile_path
		FROM media_cast mc
		JOIN people p ON p.id = mc.person_id
		WHERE mc.media_id = $1
		ORDER BY mc.cast_order, p.name
	`, mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load cast"})
		return
	}
	defer rows.Close()
	cast := []castEntry{}
	for rows.Next() {
		var entry castEntry
		var profilePath string
		if err := rows.Scan(&entry.PersonID, &entry.Name, &entry.Character, &profilePath); err != nil {
			s.logDebug("cast: skipped a row that failed to scan: %v", err)
			continue
		}
		entry.ProfileURL = profileAssetURL(profilePath)
		cast = append(cast, entry)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load cast"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"cast": cast})
}

// Credits are restricted to libraries the caller may access
func (s *Server) getPerson(c *gin.Context) {
	personID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid person id"})
		return
	}
	var name, profilePath string
	var tmdbID sql.NullInt64
	if err := s.db.QueryRow(`SELECT name, profile_path, tmdb_person_id FROM people WHERE id = $1`, personID).Scan(&name, &profilePath, &tmdbID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Person not found"})
		return
	}
	details, known, err := s.loadPersonDetails(c.Request.Context(), personID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load person"})
		return
	}
	// The first open asks the provider once, later opens read what it stored until the lookup is due again
	if !known && tmdbID.Valid && !s.lookupPause.active() {
		if err := s.fetchPersonDetails(c.Request.Context(), personID, tmdbID.Int64); err != nil {
			if errors.Is(err, errLookupUnanswered) {
				s.lookupPause.start()
			}
			s.logDebug("person details for %s not fetched: %v", personID, err)
		}
		details, _, _ = s.loadPersonDetails(c.Request.Context(), personID)
	}

	query := `
		SELECT m.id, m.title, m.poster_url, m.backdrop_url, m.release_date, m.media_type,
		       m.rating_average, mc.character
		FROM media_cast mc
		JOIN media m ON m.id = mc.media_id
		WHERE mc.person_id = $1
	`
	args := []any{personID}
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	query += " ORDER BY m.release_date DESC NULLS LAST, m.title"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load filmography"})
		return
	}
	defer rows.Close()

	type personMedia struct {
		ID            string   `json:"id"`
		Title         string   `json:"title"`
		PosterURL     *string  `json:"poster_url,omitempty"`
		BackdropURL   *string  `json:"backdrop_url,omitempty"`
		ReleaseDate   *string  `json:"release_date,omitempty"`
		MediaType     string   `json:"media_type"`
		RatingAverage *float64 `json:"rating_average,omitempty"`
		Character     string   `json:"character,omitempty"`
	}
	media := []personMedia{}
	for rows.Next() {
		var item personMedia
		var poster, backdrop sql.NullString
		var release sql.NullTime
		var rating sql.NullFloat64
		if err := rows.Scan(&item.ID, &item.Title, &poster, &backdrop, &release, &item.MediaType, &rating, &item.Character); err != nil {
			s.logDebug("person credits: skipped a row that failed to scan: %v", err)
			continue
		}
		if poster.Valid {
			item.PosterURL = &poster.String
		}
		if backdrop.Valid {
			item.BackdropURL = &backdrop.String
		}
		if release.Valid {
			formatted := release.Time.Format("2006-01-02")
			item.ReleaseDate = &formatted
		}
		if rating.Valid {
			item.RatingAverage = &rating.Float64
		}
		media = append(media, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load filmography"})
		return
	}

	person := struct {
		ID           uuid.UUID `json:"id"`
		Name         string    `json:"name"`
		ProfileURL   *string   `json:"profile_url,omitempty"`
		TMDBPersonID int64     `json:"tmdb_person_id,omitempty"`
		personDetailsResponse
	}{ID: personID, Name: name, ProfileURL: profileAssetURL(profilePath), TMDBPersonID: tmdbID.Int64, personDetailsResponse: details}
	c.JSON(http.StatusOK, gin.H{"person": person, "media": media})
}
