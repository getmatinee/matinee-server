// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The stored details of one music artist for the artist page, fetched once on the first open

package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Lookups that found nothing are asked again after this long
const artistDetailsRetry = 30 * 24 * time.Hour

type musicArtistDetails struct {
	Name       string  `json:"name"`
	Biography  string  `json:"biography,omitempty"`
	Country    string  `json:"country,omitempty"`
	FormedYear int     `json:"formed_year,omitempty"`
	BornYear   int     `json:"born_year,omitempty"`
	DiedYear   int     `json:"died_year,omitempty"`
	Genre      string  `json:"genre,omitempty"`
	Website    string  `json:"website,omitempty"`
	ThumbURL   *string `json:"thumb_url,omitempty"`
}

// The known result is false when nobody looked the artist up yet or the lookup is due again
func (s *Server) loadArtist(c *gin.Context, name, wantedLanguage string) (musicArtistDetails, bool, error) {
	details := musicArtistDetails{Name: strings.TrimSpace(name)}
	stored, err := metadata.LoadStoredArtist(c.Request.Context(), s.db, name)
	if err != nil || stored == nil {
		return details, false, err
	}
	if stored.Name != "" {
		details.Name = stored.Name
	}
	details.Biography, details.Country, details.Genre, details.Website = stored.Biography, stored.Country, stored.Genre, stored.Website
	details.FormedYear, details.BornYear, details.DiedYear = stored.FormedYear, stored.BornYear, stored.DiedYear
	details.ThumbURL = profileAssetURL(stored.ThumbPath)
	return details, !detailsDue(stored.LookupLanguage, wantedLanguage, details.Biography, stored.FetchedAt, time.Now(), artistDetailsRetry), nil
}

func (s *Server) getMusicArtist(c *gin.Context) {
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name required"})
		return
	}
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return
	}
	settings, allowed := s.artistLookupSettings(libraryID)
	details, known, err := s.loadArtist(c, name, settings.ProviderLanguage)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load artist"})
		return
	}
	if !known && allowed && !s.lookupPause.active() && !metadata.IsVariousArtists(name) && !requestKidsModeActive(c) && s.artistVisible(c, libraryID, name) {
		fetcher := metadata.NewMetadataFetcher(settings).WithContext(c.Request.Context())
		// Page views read the sidecars of the artist folder and leave writing them to the library jobs
		sidecars := metadata.ArtistSidecars{MediaRoot: s.config.MediaPath, PreferLocal: settings.PreferLocal}
		found, err := fetcher.ArtistDetails(name)
		if err != nil {
			// Leaving the page cancels the request, which says nothing about the provider
			if c.Request.Context().Err() == nil {
				s.lookupPause.start()
			}
			err = metadata.SyncArtistSidecars(c.Request.Context(), s.db, name, sidecars)
		} else {
			err = metadata.StoreArtist(c.Request.Context(), s.db, s.config.MetadataCachePath, name, settings.ProviderLanguage, found, sidecars)
		}
		if err != nil {
			s.logDebug("artist details for %q not stored: %v", name, err)
		}
		details, _, _ = s.loadArtist(c, name, settings.ProviderLanguage)
	}
	c.JSON(http.StatusOK, gin.H{"artist": details})
}

// Lookups spend the shared provider quota and store files, so only an artist of an album the caller can see is looked up
func (s *Server) artistVisible(c *gin.Context, libraryID *uuid.UUID, name string) bool {
	scope, args := s.musicArtistScope(c, libraryID, "")
	fold := database.SQLDialect().Fold
	scope += " AND " + artistGroupExpr() + " = " + fold(fmt.Sprintf("$%d", len(args)+1))
	var visible bool
	if err := s.db.QueryRowContext(c.Request.Context(), `SELECT EXISTS (SELECT 1 `+scope+`)`, append(args, name)...).Scan(&visible); err != nil {
		s.logDebug("artist %q not looked up, its visibility could not be read: %v", name, err)
		return false
	}
	return visible
}

// Libraries with lookups off keep their artists offline too, and without a library the server settings decide
func (s *Server) artistLookupSettings(libraryID *uuid.UUID) (models.MetadataSettings, bool) {
	if libraryID == nil {
		return s.currentMetadataSettings(), true
	}
	library, err := s.loadLibrary(*libraryID)
	if err != nil || !scanner.LibraryMetadataLookupsEnabled(library) {
		return models.MetadataSettings{}, false
	}
	return s.metadataSettingsForLibrary(library), true
}
