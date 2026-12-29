// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Points stored pictures at the new folder after the files beside them moved there

package scanner

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

const assetURLPrefix = "/api/assets?path="

// The width of the columns that hold these addresses
const maxAssetURL = 500

type folderMove struct {
	from, to string
}

// The topmost folder whose name changed on the way from one file path to the other, false when the file stayed in its folder
func movedFolder(old, next string) (folderMove, bool) {
	from, to := path.Dir(filepath.ToSlash(old)), path.Dir(filepath.ToSlash(next))
	for from != to && path.Base(from) == path.Base(to) {
		from, to = path.Dir(from), path.Dir(to)
	}
	return folderMove{from: from, to: to}, from != to && from != "." && from != "/"
}

// The stored address of a picture on its new path, or "" when it did not move along
func (r *Scanner) followedAsset(assetURL string, folders map[folderMove]bool) string {
	stored := metadata.AssetPathFromURL(assetURL)
	if !strings.HasPrefix(assetURL, assetURLPrefix) || stored == "" || filepath.IsAbs(stored) {
		return ""
	}
	if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, stored)); !os.IsNotExist(err) {
		return ""
	}
	for folder := range folders {
		rest, ok := strings.CutPrefix(filepath.ToSlash(stored), folder.from+"/")
		if !ok {
			continue
		}
		next := folder.to + "/" + rest
		if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, next)); err != nil {
			continue
		}
		if moved := assetURLPrefix + url.QueryEscape(next); len(moved) <= maxAssetURL {
			return moved
		}
	}
	return ""
}

// Covers a playlist or a book series took from a title carry the title's own address, so they change with it
func (r *Scanner) moveArtwork(ctx context.Context, tx *sql.Tx, moves map[string]fileMove) error {
	folders := map[uuid.UUID]map[folderMove]bool{}
	for old, file := range moves {
		if folder, ok := movedFolder(old, file.path); ok {
			if folders[file.mediaID] == nil {
				folders[file.mediaID] = map[folderMove]bool{}
			}
			folders[file.mediaID][folder] = true
		}
	}
	for media, moved := range folders {
		for _, picture := range []struct{ table, column, where string }{
			{"media", "poster_url", `id = $1`},
			{"media", "backdrop_url", `id = $1`},
			{"tv_seasons", "poster_url", `series_id IN (SELECT id FROM tv_series WHERE media_id = $1)`},
			{"tv_episodes", "still_url", `season_id IN (SELECT ts.id FROM tv_seasons ts JOIN tv_series s ON s.id = ts.series_id WHERE s.media_id = $1)`},
		} {
			stored, err := assetURLs(ctx, tx, `SELECT id, `+picture.column+` FROM `+picture.table+` WHERE `+picture.column+` IS NOT NULL AND `+picture.where, media)
			if err != nil {
				return err
			}
			for id, was := range stored {
				next := r.followedAsset(was, moved)
				if next == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE `+picture.table+` SET `+picture.column+` = $2 WHERE id = $1`, id, next); err != nil {
					return err
				}
				if picture.table != "media" || picture.column != "poster_url" {
					continue
				}
				for _, copied := range []string{
					`UPDATE playlists SET cover_url = $2 WHERE cover_url = $1`,
					`UPDATE book_series_meta SET poster_url = $2 WHERE poster_url = $1`,
				} {
					if _, err := tx.ExecContext(ctx, copied, was, next); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func assetURLs(ctx context.Context, tx *sql.Tx, query string, media uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := tx.QueryContext(ctx, query, media)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var stored string
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, err
		}
		out[id] = stored
	}
	return out, rows.Err()
}
