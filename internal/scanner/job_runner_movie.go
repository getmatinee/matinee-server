// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Movie and generic library scanning and provider metadata fetching

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

type scannedFile struct {
	path  string
	size  int64
	mtime int64
}

func (r *Scanner) scanGenericLibrary(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	var files []scannedFile
	seen := map[string]struct{}{}
	for _, libraryPath := range library.Paths {
		resolved := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)
		info, err := os.Stat(resolved)
		if err != nil {
			logf.Warnf("Skipping library path %s: %v", resolved, err)
			continue
		}
		if !info.IsDir() {
			logf.Warnf("Skipping library path %s, not a directory", resolved)
			continue
		}

		for _, dir := range scanScopeOf(ctx).dirs(resolved) {
			if err := walkIndexableFiles(ctx, library.LibraryType, dir, logf, func(path string, info os.FileInfo) {
				cleaned := filepath.Clean(path)
				if _, exists := seen[cleaned]; exists {
					return
				}
				seen[cleaned] = struct{}{}
				files = append(files, scannedFile{path: cleaned, size: info.Size(), mtime: info.ModTime().Unix()})
			}); err != nil {
				return err
			}
		}
	}

	endDiscovery(ctx)
	known := r.loadKnownFiles(library.ID)
	parts := groupMovieParts(scannedFilePaths(files))
	pool := newMetaFetchPool(ctx, logf)
	defer pool.wait()

	var newFiles, skipped, failed int
	tally := scanTallyOf(ctx)
	total := len(files)
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil {
			progress := 0
			if total > 0 {
				progress = (i * 100) / total
			}
			report(progress, filepath.Base(file.path))
		}
		relativePath := r.deps.RelativeFromMediaRoot(filepath.Clean(file.path))
		if kf, ok := known[relativePath]; ok {
			left, err := r.refreshKnownFile(ctx, kf, file)
			switch {
			case err != nil:
				failed++
				logf.Warnf("Could not refresh %s: %v", file.path, err)
			case left:
				skipped++
			}
			tally.known(kf, left, err)
			continue
		}
		created, err := r.ensureMediaForFile(ctx, library, file, parts, pool, logf)
		if err != nil {
			logf.Warnf("Failed to index %s: %v", file.path, err)
			failed++
			tally.failed++
			continue
		}
		if created {
			newFiles++
			tally.added++
			logf.Debugf("Indexed %s", file.path)
		}
	}

	if report != nil {
		report(99, "Fetching metadata...")
	}
	pool.wait()

	if err := r.mergeSplitMovieParts(library, parts.groups(), logf); err != nil {
		logf.Warnf("Could not stack every split movie, the rest of the scan continues: %v", err)
	}
	if err := r.cleanupMissingFiles(ctx, library, logf); err != nil {
		logf.Warnf("Could not finish missing-file cleanup, the indexed files are kept: %v", err)
	}
	r.reconcileSidecarSubtitles(ctx, library)
	logf.Summaryf(failed, newFiles, "Scan summary: %d media files inspected, %d new items added, %d unchanged skipped", total, newFiles, skipped)
	return nil
}

func (r *Scanner) ensureMediaForFile(ctx context.Context, library *models.Library, file scannedFile, parts moviePartIndex, pool *metaFetchPool, logf jobLogger) (bool, error) {
	cleaned := filepath.Clean(file.path)
	relativePath := r.deps.RelativeFromMediaRoot(cleaned)

	var existingLibrary uuid.UUID
	switch err := r.deps.DB.QueryRow(`SELECT m.library_id FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE mf.file_path = $1`, relativePath).Scan(&existingLibrary); err {
	case nil:
		// One path belongs to one row, so another library holding it hides the file here until that library rescans
		if existingLibrary != library.ID {
			logf.Warnf("Skipping %s, another library still holds this path", relativePath)
		}
		return false, nil
	case sql.ErrNoRows:
	default:
		return false, err
	}

	stem := filepath.Base(cleaned)
	mediaID := uuid.New()
	created := true
	partNumber := 0
	if part, stacked := parts[cleaned]; stacked {
		stem = part.group.titleStem()
		partNumber = part.index
		if existingID, ok := r.mediaOfStackedGroup(library, part.group, relativePath); ok {
			mediaID = existingID
			created = false
		}
	}

	title := SourceTitle(library, filepath.Join(filepath.Dir(cleaned), stem), "movie")
	mediaType := mapLibraryMediaType(library.LibraryType)
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if created {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO media (id, library_id, title, media_type, created_at, updated_at)
			VALUES ($1, $2, $3, $4, NOW(), NOW())
		`, mediaID, library.ID, title, mediaType); err != nil {
			return false, err
		}
	}
	mediaFileID, err := insertMediaFile(ctx, tx, mediaID, cleaned, relativePath, file, partNumber)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	// Probing and provider work must not hold the database write transaction
	if mediatype.IsVideoFile(cleaned) {
		if _, err := r.probeAndStoreTracks(ctx, mediaFileID, cleaned); err != nil && ctx.Err() == nil {
			scanTallyOf(ctx).failed++
			logf.Warnf("Could not read the new file %s: %v", cleaned, err)
		}
	}
	if !created {
		return false, nil
	}

	if pool != nil {
		pool.submit(func() {
			_ = r.FetchAndApplyMovieMetadata(ctx, library, mediaID, cleaned, title, false, false)
		})
	}

	r.emitMediaAdded(library, mediaID, title, mediaType)

	return true, nil
}

func insertMediaFile(ctx context.Context, tx *sql.Tx, mediaID uuid.UUID, absolutePath, relativePath string, file scannedFile, partNumber int) (uuid.UUID, error) {
	var mimeValue sql.NullString
	if mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(absolutePath))); mimeType != "" {
		mimeValue.String = mimeType
		mimeValue.Valid = true
	}

	mediaFileID := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO media_files (id, media_id, file_path, track_number, file_size, mtime, mime_type, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
	`, mediaFileID, mediaID, relativePath, nullableInt(partNumber), file.size, file.mtime, mimeValue); err != nil {
		return uuid.Nil, err
	}

	return mediaFileID, nil
}

func (r *Scanner) FetchAndApplyMovieMetadata(ctx context.Context, library *models.Library, mediaID uuid.UUID, filePath, title string, force, forceRemote bool) error {
	return fetchAndApplyTitle(r, ctx, library, mediaID, title, "movie", filepath.Dir(filePath), force, forceRemote,
		func(fetcher *metadata.MetadataFetcher) (*metadata.MovieDetails, string, *metadata.LocalArtwork, error) {
			return fetcher.FetchMovieMetadata(title, yearFromBasename(filePath), filePath)
		},
		func(apply *metadata.ApplyContext, details *metadata.MovieDetails, provider string) error {
			return apply.ApplyMovieDetails(mediaID, filePath, details, provider)
		})
}

// Movies and series differ only in their fetch, their apply and the folder local artwork belongs to, which label names in the logs
func fetchAndApplyTitle[D any](r *Scanner, ctx context.Context, library *models.Library, mediaID uuid.UUID, title, label, artDir string, force, forceRemote bool,
	fetch func(*metadata.MetadataFetcher) (*D, string, *metadata.LocalArtwork, error),
	applyDetails func(*metadata.ApplyContext, *D, string) error) error {
	return r.runMetadataFetch(ctx, mediaID, library, forceRemote, func(settings models.MetadataSettings, apply metadata.ApplyContext) error {
		if len(settings.ProviderPriority) == 0 {
			return errors.New("no metadata providers configured")
		}
		if !force && r.mediaMetadataComplete(mediaID) {
			return errMetadataSkip
		}

		settings, localOnly := fetchSettings(library, settings, force)
		fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
		if forceRemote {
			fetcher.ForceRemote()
		} else {
			ids := &fetcher.StoredTitleIDs
			if err := r.deps.DB.QueryRowContext(ctx, `
				SELECT COALESCE(CAST(tmdb_id AS TEXT), ''), COALESCE(CAST(tvdb_id AS TEXT), ''), COALESCE(imdb_id, '')
				FROM media WHERE id = $1`, mediaID).Scan(&ids.TMDB, &ids.TVDB, &ids.IMDB); err != nil {
				return err
			}
		}
		details, provider, localArt, err := fetch(fetcher)
		if err != nil {
			r.deps.LogDebug("Failed to fetch %s metadata for %s: %v", label, title, err)
			if localArt != nil {
				apply.ApplyLocalArtwork(mediaID, artDir, localArt)
			}
			if localOnly {
				return errMetadataSkip
			}
			return err
		}

		if err := applyDetails(&apply, details, provider); err != nil {
			r.deps.LogDebug("Failed to apply %s metadata for %s: %v", label, title, err)
			return err
		}
		if localArt != nil {
			apply.ApplyLocalArtwork(mediaID, artDir, localArt)
		}
		return nil
	})
}

func (r *Scanner) fetchAndApplyMovieMetadataByID(ctx context.Context, library *models.Library, mediaID uuid.UUID, filePath string, tmdbID int64) error {
	return r.runMetadataFetch(ctx, mediaID, library, false, func(settings models.MetadataSettings, apply metadata.ApplyContext) error {
		tmdb := metadata.TMDBFor(settings).WithContext(ctx)
		details, err := tmdb.GetMovieDetails(strconv.FormatInt(tmdbID, 10))
		if err != nil {
			return err
		}
		if err := apply.ApplyMovieDetails(mediaID, filePath, details, "tmdb"); err != nil {
			r.deps.LogDebug("Failed to apply movie metadata for %s: %v", mediaID, err)
			return err
		}
		return nil
	})
}

// Reports whether a known file was left alone. A failed probe keeps the old size and time, so the next scan tries again
func (r *Scanner) refreshKnownFile(ctx context.Context, kf knownMediaFile, file scannedFile) (bool, error) {
	if kf.unchanged(file.size, file.mtime) && kf.probed {
		return true, nil
	}
	if mediatype.IsVideoFile(file.path) {
		if _, err := r.probeAndStoreTracks(ctx, kf.id, file.path); errors.Is(err, errUnreadableFile) {
			_, _ = syncKnownFileStat(r.deps.DB, kf, file.size, file.mtime)
			return false, err
		} else if err != nil {
			return false, fmt.Errorf("probe: %w", err)
		}
	}
	if _, err := syncKnownFileStat(r.deps.DB, kf, file.size, file.mtime); err != nil {
		return false, fmt.Errorf("store file details: %w", err)
	}
	return false, nil
}
