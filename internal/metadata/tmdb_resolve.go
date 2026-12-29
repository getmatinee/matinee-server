// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Finds the TMDB id of an item matched elsewhere, since cast, age ratings and episode data are TMDB-only

package metadata

import (
	"context"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/models"
)

// Zero or an empty string means the item does not have that id
type StoredIDs struct {
	TMDBID int64
	TVDBID int64
	IMDBID string
}

func ResolveTMDBID(ctx context.Context, settings models.MetadataSettings, ids StoredIDs, isSeries bool) (string, bool) {
	var tmdb *TMDBProvider
	if ProviderConfigured("tmdb", settings.Providers) {
		tmdb = TMDBFor(settings).WithContext(ctx)
	}
	return ResolveTMDBIDWith(tmdb, ids, isSeries)
}

func ResolveTMDBIDWith(tmdb *TMDBProvider, ids StoredIDs, isSeries bool) (string, bool) {
	if ids.TMDBID > 0 {
		return strconv.FormatInt(ids.TMDBID, 10), true
	}
	if tmdb == nil {
		return "", false
	}
	// IMDb first, because it names one work across both catalogues while a TVDB id only ever resolves a series
	if ids.IMDBID != "" {
		if resolved, err := tmdb.FindByExternalID(ExternalSourceIMDB, ids.IMDBID, isSeries); err == nil {
			return resolved, true
		}
	}
	if isSeries && ids.TVDBID > 0 {
		if resolved, err := tmdb.FindByExternalID(ExternalSourceTVDB, strconv.FormatInt(ids.TVDBID, 10), true); err == nil {
			return resolved, true
		}
	}
	return "", false
}
