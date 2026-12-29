// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stored movie and series facts for the detail page, which never asks a provider on the request

package api

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

type mediaFactsResponse struct {
	Tagline             string   `json:"tagline,omitempty"`
	Status              string   `json:"status,omitempty"`
	Homepage            string   `json:"homepage,omitempty"`
	OriginalLanguage    string   `json:"original_language,omitempty"`
	ProductionCompanies []string `json:"production_companies,omitempty"`
	Director            string   `json:"director,omitempty"`
	IMDBID              string   `json:"imdb_id,omitempty"`
}

func (s *Server) getMediaExtended(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	var mediaType string
	var tmdbID sql.NullInt64
	var libraryID sql.NullString
	var locked, castSynced bool
	var imdbID, originalLanguage, tagline, status, studios, director, homepage sql.NullString
	if err := s.db.QueryRow(`
		SELECT media_type, tmdb_id, CAST(library_id AS TEXT), metadata_locked, cast_synced_at IS NOT NULL,
		       imdb_id, original_language, tagline, production_status, studios, director, homepage
		FROM media WHERE id = $1`, mediaID).
		Scan(&mediaType, &tmdbID, &libraryID, &locked, &castSynced,
			&imdbID, &originalLanguage, &tagline, &status, &studios, &director, &homepage); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if tmdbID.Valid && libraryID.Valid && !castSynced && !locked && mediatype.IsVisual(mediaType) {
		s.syncCastOnDemand(mediaID, mediaType, tmdbID.Int64, libraryID.String)
	}

	facts := metadata.TitleFactsFromColumns(tagline, status, studios, director, homepage)
	details := mediaFactsResponse{
		Tagline:             facts.Tagline,
		Status:              facts.Status,
		Homepage:            facts.Homepage,
		OriginalLanguage:    originalLanguage.String,
		ProductionCompanies: facts.Studios,
		Director:            facts.Director,
		IMDBID:              imdbID.String,
	}
	available := !facts.Equal(metadata.TitleFacts{}) || details.OriginalLanguage != "" || details.IMDBID != ""
	c.JSON(http.StatusOK, gin.H{"available": available, "details": details})
}

// Titles opened before the cast sweep reached them sync in the background one at a time, even with the schedule off
func (s *Server) syncCastOnDemand(mediaID uuid.UUID, mediaType string, tmdbID int64, libraryID string) {
	if !metadata.ProviderConfigured("tmdb", s.currentMetadataSettings().Providers) {
		return
	}
	if _, running := s.castOnDemand.LoadOrStore(mediaID, struct{}{}); running {
		return
	}
	started := s.startBackground(func() {
		defer s.castOnDemand.Delete(mediaID)
		if err := s.syncMediaCast(s.bgCtx(), mediaID, mediaType, tmdbID, libraryID); err != nil {
			s.recordCastSyncError(mediaID, err)
		}
	})
	if !started {
		s.castOnDemand.Delete(mediaID)
	}
}

// Fills only the facts a title is still missing. Trailers the provider was asked for and has none of are marked, which reports no fill
func fillTitleFacts(ctx context.Context, tx *sql.Tx, mediaID uuid.UUID, ext *metadata.ExtendedDetails) (bool, error) {
	var tagline, status, studios, director, homepage, trailer, trailers, imdbID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT tagline, production_status, studios, director, homepage, trailer_url, trailers, imdb_id FROM media WHERE id = $1`, mediaID).
		Scan(&tagline, &status, &studios, &director, &homepage, &trailer, &trailers, &imdbID); err != nil {
		return false, err
	}
	stored := metadata.TitleFactsFromColumns(tagline, status, studios, director, homepage)
	stored.Trailer = trailer.String
	stored.Trailers = metadata.DecodeTrailers(trailers.String)
	filled := stored.OrElse(ext.TitleFacts)
	changed := !filled.Equal(stored)
	trailersColumn := metadata.EncodeTrailers(filled.Trailers)
	if trailersColumn == "" {
		trailersColumn = trailers.String
		if ext.TrailersAsked {
			trailersColumn = metadata.NoTrailers
		}
	}
	if changed || trailersColumn != trailers.String {
		if _, err := tx.ExecContext(ctx, `
			UPDATE media SET tagline = $2, production_status = $3, studios = $4, director = $5, homepage = $6, trailer_url = $7, trailers = $8
			WHERE id = $1`, mediaID, database.NullIfBlank(filled.Tagline), database.NullIfBlank(filled.Status),
			database.NullIfBlank(metadata.EncodeStudios(filled.Studios)), database.NullIfBlank(filled.Director), database.NullIfBlank(filled.Homepage),
			database.NullIfBlank(filled.Trailer), database.NullIfBlank(trailersColumn)); err != nil {
			return false, err
		}
	}
	if imdbID.String == "" && ext.IMDBID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE media SET imdb_id = $2 WHERE id = $1`, mediaID, ext.IMDBID); err != nil {
			return false, err
		}
		changed = true
	}
	if language := transcode.NormalizeLang(ext.OriginalLanguage); language != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE media SET original_language = $2
			WHERE id = $1 AND COALESCE(original_language, '') <> $2`, mediaID, language); err != nil {
			return false, err
		}
	}
	return changed, nil
}
