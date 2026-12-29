// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Enriches a freshly matched item during its scan, so a new title need not wait a day for the sweeps

package api

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

// Called the moment a match lands, and the sweeps retry whatever fails here
func (s *Server) enrichMatchedMedia(ctx context.Context, mediaID uuid.UUID) error {
	var mediaType string
	var tmdbID, tvdbID sql.NullInt64
	var imdbID, libraryID sql.NullString
	var certification sql.NullString
	var castSyncedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT media_type, tmdb_id, tvdb_id, imdb_id, CAST(library_id AS TEXT), certification, cast_synced_at
		FROM media WHERE id = $1
	`, mediaID).Scan(&mediaType, &tmdbID, &tvdbID, &imdbID, &libraryID, &certification, &castSyncedAt)
	if err != nil {
		return err
	}
	if !mediatype.IsVisual(mediaType) {
		return nil
	}

	tmdb, _, err := s.tmdbForMedia(ctx, libraryID.String)
	if errors.Is(err, errEnrichmentDisabled) {
		return nil
	}
	if err != nil {
		return err
	}
	resolved, ok := metadata.ResolveTMDBIDWith(tmdb, metadata.StoredIDs{
		TMDBID: tmdbID.Int64,
		TVDBID: tvdbID.Int64,
		IMDBID: imdbID.String,
	}, mediatype.IsSeries(mediaType))
	if !ok {
		return ctx.Err()
	}
	id, err := strconv.ParseInt(resolved, 10, 64)
	if err != nil {
		return err
	}
	// An id found at another catalogue is worth keeping, because the sweeps and the episode fetch select on it
	if !tmdbID.Valid {
		if _, err := s.db.ExecContext(ctx, `UPDATE media SET tmdb_id = $2, updated_at = NOW() WHERE id = $1`, mediaID, id); err != nil {
			return err
		}
	}

	var firstErr error
	if !castSyncedAt.Valid {
		if err := s.syncMediaCast(ctx, mediaID, mediaType, id, libraryID.String); err != nil {
			if ctx.Err() == nil && !errors.Is(err, errEnrichmentDisabled) {
				s.recordCastSyncError(mediaID, err)
			}
			firstErr = err
		}
	}
	if !certification.Valid {
		if err := s.syncMediaCertification(ctx, mediaID, mediaType, id, libraryID.String); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
