// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Writes a media item's poster and backdrop, where an image an admin chose stays until the admin removes it

package metadata

import (
	"context"
	"database/sql"
	"net/url"

	"github.com/google/uuid"
)

func artworkColumns(kind string) (string, string) {
	if kind == "backdrop" {
		return "backdrop_url", "backdrop_chosen"
	}
	return "poster_url", "poster_chosen"
}

// An explicit write marks the image as chosen, and an automatic write never replaces a chosen one
func SetMediaArtwork(ctx context.Context, db *sql.DB, mediaID uuid.UUID, kind, assetURL string, explicit bool) error {
	column, chosen := artworkColumns(kind)
	if explicit {
		_, err := db.ExecContext(ctx, `UPDATE media SET `+column+` = $1, `+chosen+` = TRUE, updated_at = NOW() WHERE id = $2`, assetURL, mediaID)
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE media SET `+column+` = $1, updated_at = NOW() WHERE id = $2 AND NOT `+chosen, assetURL, mediaID)
	return err
}

// Empties the image and hands it back to the automatic rules, so the next scan or refresh fills it again
func ClearMediaArtwork(ctx context.Context, db *sql.DB, mediaID uuid.UUID, kind string) error {
	column, chosen := artworkColumns(kind)
	_, err := db.ExecContext(ctx, `UPDATE media SET `+column+` = NULL, `+chosen+` = FALSE, updated_at = NOW() WHERE id = $1`, mediaID)
	return err
}

// True on a read error too, since an overwritten chosen image cannot be brought back
func MediaArtworkChosen(ctx context.Context, db *sql.DB, mediaID uuid.UUID, kind string) bool {
	_, chosen := artworkColumns(kind)
	var isChosen bool
	if err := db.QueryRowContext(ctx, `SELECT `+chosen+` FROM media WHERE id = $1`, mediaID).Scan(&isChosen); err != nil {
		return true
	}
	return isChosen
}

// The path query of an /api/assets URL, relative to the media root or absolute inside the metadata cache, or "" for any other URL
func AssetPathFromURL(assetURL string) string {
	u, err := url.Parse(assetURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("path")
}
