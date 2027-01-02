// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Takes over the titles of a folder that only their present library does not name, with their history and metadata

package scanner

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func insideAny(roots []string, abs string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return mediapath.Within(root, abs) })
}

type releasedMedia struct {
	sameType bool
	stays    bool
	files    []missingMediaFile
}

// Each path belongs to one row, so rows left behind by another library would hide the files from this one
func (r *Scanner) claimReleasedFolders(ctx context.Context, library *models.Library, logf jobLogger) error {
	mine := r.libraryRoots(library)
	roots, err := r.otherLibraryRoots(ctx, library.ID)
	if err != nil {
		return err
	}
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, m.id, m.media_type, m.library_id, l.library_type
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		JOIN libraries l ON l.id = m.library_id
		WHERE m.library_id <> $1 AND l.plugin_id IS NULL
	`, library.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	released := map[uuid.UUID]*releasedMedia{}
	for rows.Next() {
		var file missingMediaFile
		var owner uuid.UUID
		var ownerType string
		if err := rows.Scan(&file.mediaFileID, &file.filePath, &file.mediaID, &file.mediaType, &owner, &ownerType); err != nil {
			return err
		}
		media := released[file.mediaID]
		if media == nil {
			media = &releasedMedia{sameType: ownerType == library.LibraryType}
			released[file.mediaID] = media
		}
		abs := filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, file.filePath))
		if insideAny(mine, abs) && !insideAny(roots[owner], abs) {
			media.files = append(media.files, file)
		} else {
			media.stays = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var moved []uuid.UUID
	var dropped []missingMediaFile
	for id, media := range released {
		switch {
		case len(media.files) == 0:
		case media.sameType && !media.stays:
			moved = append(moved, id)
		default:
			dropped = append(dropped, media.files...)
		}
	}
	if len(moved) > 0 {
		if _, err := r.deps.DB.ExecContext(ctx, `UPDATE media SET library_id = $1, updated_at = NOW() WHERE id IN `+database.In(2, len(moved)),
			database.Expand([]any{library.ID}, moved)...); err != nil {
			return err
		}
		logf.Infof("Took over %d titles from a library that no longer holds their folder", len(moved))
	}
	if len(dropped) > 0 {
		if _, _, _, err := r.removeMissingFiles(library, dropped, 0); err != nil {
			return err
		}
		logf.Infof("Released %d files that another library no longer holds", len(dropped))
	}
	return nil
}

func (r *Scanner) otherLibraryRoots(ctx context.Context, libraryID uuid.UUID) (map[uuid.UUID][]string, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `SELECT library_id, path FROM library_paths WHERE library_id <> $1`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roots := map[uuid.UUID][]string{}
	for rows.Next() {
		var id uuid.UUID
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		roots[id] = append(roots[id], filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, path)))
	}
	return roots, rows.Err()
}
