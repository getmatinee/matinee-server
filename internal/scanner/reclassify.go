// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// In-place conversion between the two documentary item shapes, run by the admin reclassify endpoint after it stores the override

package scanner

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Reclassify runs outside a job, so every line goes to the debug log
func (r *Scanner) reclassifyLogger() jobLogger {
	return func(_, message string) { r.deps.LogDebug("reclassify: %s", message) }
}

// Creates the series, seasons and episodes for dir and adopts any flat rows already scanned from it
func (r *Scanner) ConvertDirToSeries(ctx context.Context, library *models.Library, dirRel string) (uuid.UUID, error) {
	showPath := mediapath.Resolve(r.deps.Config.MediaPath, dirRel)
	known := r.loadKnownFiles(library.ID)
	pool := newMetaFetchPool(ctx, r.reclassifyLogger())
	defer pool.wait()

	logf := r.reclassifyLogger()
	if _, _, err := r.processTVShow(ctx, library, showPath, "documentary_series", logf, known, pool); err != nil {
		return uuid.Nil, fmt.Errorf("could not convert every episode. The indexed ones were kept: %w", err)
	}
	if _, err := r.adoptFlatMediaIntoSeries(ctx, library, showPath); err != nil {
		return uuid.Nil, fmt.Errorf("could not convert every episode. The indexed ones were kept: %w", err)
	}

	var seriesMediaID uuid.UUID
	err := r.deps.DB.QueryRowContext(ctx, `
		SELECT m.id FROM media m
		JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1 AND ts.root_path = $2
	`, library.ID, dirRel).Scan(&seriesMediaID)
	return seriesMediaID, err
}

// One media row per file, with files and memberships carried over before the series row goes
func (r *Scanner) ConvertSeriesToFlat(ctx context.Context, library *models.Library, seriesMediaID uuid.UUID) ([]uuid.UUID, error) {
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`
		SELECT id, file_path FROM media_files WHERE media_id = $1 ORDER BY file_path
	`, seriesMediaID)
	if err != nil {
		return nil, err
	}
	type fileRow struct {
		id   uuid.UUID
		path string
	}
	var files []fileRow
	for rows.Next() {
		var f fileRow
		if err := rows.Scan(&f.id, &f.path); err != nil {
			rows.Close()
			return nil, err
		}
		files = append(files, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var newIDs []uuid.UUID
	for _, f := range files {
		title := guessTitleFromFilename(filepath.Base(f.path))
		newID := uuid.New()
		if _, err := tx.Exec(`
			INSERT INTO media (id, library_id, title, media_type, created_at, updated_at)
			VALUES ($1, $2, $3, 'documentary', NOW(), NOW())
		`, newID, library.ID, title); err != nil {
			return nil, err
		}
		if err := moveMediaFile(tx, f.id, seriesMediaID, newID); err != nil {
			return nil, err
		}
		if err := copyMediaMemberships(tx, []uuid.UUID{seriesMediaID}, newID); err != nil {
			return nil, err
		}
		newIDs = append(newIDs, newID)
	}

	if _, err := tx.Exec(`DELETE FROM media WHERE id = $1`, seriesMediaID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	pool := newMetaFetchPool(ctx, r.reclassifyLogger())
	defer pool.wait()
	for index, f := range files {
		mediaID := newIDs[index]
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, f.path)
		title := guessTitleFromFilename(filepath.Base(f.path))
		pool.submit(func() { _ = r.FetchAndApplyMovieMetadata(ctx, library, mediaID, fullPath, title, false, false) })
	}
	return newIDs, nil
}
