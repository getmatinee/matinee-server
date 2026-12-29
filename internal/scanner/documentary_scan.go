// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Documentary library scanner. Single documentaries are flat media rows and series reuse the tv_series pipeline

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (r *Scanner) scanDocumentaryLibrary(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	overrides, err := r.loadKindOverrides(library.ID)
	if err != nil {
		return fmt.Errorf("failed to load documentary overrides: %w", err)
	}

	type docDir struct {
		path string
		kind string
	}
	var looseFiles []scannedFile
	var dirs []docDir
	seen := map[string]struct{}{}
	addFolder := func(folder string) error {
		for _, dir := range r.documentaryDirs(folder) {
			kind, err := r.classifyDocumentaryDir(ctx, dir, overrides[r.deps.RelativeFromMediaRoot(dir)], logf)
			if err != nil {
				return err
			}
			dirs = append(dirs, docDir{dir, kind})
		}
		return nil
	}
	scope := scanScopeOf(ctx)
	for _, libraryPath := range library.Paths {
		root := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			logf.Warnf("Skipping library path %s: %v", root, err)
			continue
		}
		if units := scope.dirs(root); len(units) != 1 || units[0] != root {
			for _, unit := range units {
				if _, dup := seen[unit]; dup {
					continue
				}
				seen[unit] = struct{}{}
				if err := addFolder(unit); err != nil {
					return err
				}
			}
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			logf.Errorf("Failed to read %s: %v", root, err)
			continue
		}
		single := singleTitleFolder(library.LibraryType, root, entries)
		for _, entry := range entries {
			name := entry.Name()
			isDirEntry := entryIsDir(root, entry)
			if mediatype.IsIgnoredDir(name) || (isDirEntry && skipsTitleDir(name, single)) {
				continue
			}
			cleaned := filepath.Clean(filepath.Join(root, name))
			if _, dup := seen[cleaned]; dup {
				continue
			}
			seen[cleaned] = struct{}{}
			if !isDirEntry {
				if mediatype.ShouldIndex(library.LibraryType, cleaned) {
					if fi, err := os.Stat(cleaned); err == nil {
						looseFiles = append(looseFiles, scannedFile{path: cleaned, size: fi.Size(), mtime: fi.ModTime().Unix()})
					}
				}
				continue
			}
			if err := addFolder(cleaned); err != nil {
				return err
			}
		}
	}

	endDiscovery(ctx)
	known := r.loadKnownFiles(library.ID)
	pool := newMetaFetchPool(ctx, logf)
	defer pool.wait()

	var newItems, newSeries, skipped, failed int
	total := len(dirs) + len(looseFiles)
	step := 0
	progress := func(label string) {
		if report != nil && total > 0 {
			report((step*100)/total, label)
		}
		step++
	}

	indexFlat := func(file scannedFile, parts moviePartIndex) {
		relativePath := r.deps.RelativeFromMediaRoot(file.path)
		if kf, ok := known[relativePath]; ok {
			left, err := r.refreshKnownFile(ctx, kf, file)
			switch {
			case err != nil:
				failed++
				logf.Warnf("Could not refresh %s: %v", file.path, err)
			case left:
				skipped++
			}
			scanTallyOf(ctx).known(kf, left, err)
			return
		}
		created, err := r.ensureMediaForFile(ctx, library, file, parts, pool, logf)
		if err != nil {
			failed++
			scanTallyOf(ctx).failed++
			logf.Warnf("Failed to index %s: %v", file.path, err)
			return
		}
		if created {
			newItems++
			scanTallyOf(ctx).added++
			logf.Debugf("Indexed %s", file.path)
		}
	}

	looseParts := groupMovieParts(scannedFilePaths(looseFiles))
	partGroups := looseParts.groups()
	for _, file := range looseFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress(filepath.Base(file.path))
		indexFlat(file, looseParts)
	}

	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress(filepath.Base(d.path))
		if d.kind == "series" {
			added, _, err := r.processTVShow(ctx, library, d.path, "documentary_series", logf, known, pool)
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				failed++
				logf.Warnf("Failed to index documentary series %s: %v", d.path, err)
				continue
			}
			converted, err := r.adoptFlatMediaIntoSeries(ctx, library, d.path)
			if err != nil {
				return err
			}
			if converted > 0 {
				logf.Infof("Converted %d flat items under %s into the series", converted, filepath.Base(d.path))
			}
			if added {
				newSeries++
				logf.Debugf("Indexed documentary series %s", d.path)
			}
			continue
		}
		var dirFiles []scannedFile
		if err := walkIndexableFiles(ctx, library.LibraryType, d.path, logf, func(path string, info os.FileInfo) {
			dirFiles = append(dirFiles, scannedFile{path: filepath.Clean(path), size: info.Size(), mtime: info.ModTime().Unix()})
		}); err != nil {
			return err
		}
		// Files are only recognized as parts of a movie once their siblings are known
		dirParts := groupMovieParts(scannedFilePaths(dirFiles))
		partGroups = append(partGroups, dirParts.groups()...)
		for _, file := range dirFiles {
			if err := ctx.Err(); err != nil {
				return err
			}
			indexFlat(file, dirParts)
		}
	}

	if report != nil {
		report(99, "Fetching metadata...")
	}
	pool.wait()

	if err := r.mergeSplitMovieParts(library, partGroups, logf); err != nil {
		logf.Warnf("Could not stack every split movie, the rest of the scan continues: %v", err)
	}
	if err := r.cleanupMissingFiles(ctx, library, logf); err != nil {
		logf.Warnf("Could not finish missing-file cleanup, the indexed files are kept: %v", err)
	}
	r.reconcileSidecarSubtitles(ctx, library)
	logf.Summaryf(failed, newItems+newSeries, "Scan summary: %d new documentaries, %d new documentary series, %d unchanged skipped", newItems, newSeries, skipped)
	return nil
}

func (r *Scanner) documentaryDirs(dir string) []string {
	if hasShowMarker(dir) {
		return []string{dir}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{dir}
	}
	var children []string
	single := singleTitleFolder("documentary", dir, entries)
	for _, entry := range entries {
		name := entry.Name()
		isDirEntry := entryIsDir(dir, entry)
		if mediatype.IsIgnoredDir(name) || (isDirEntry && skipsTitleDir(name, single)) {
			continue
		}
		if !isDirEntry {
			if mediatype.ShouldIndex("documentary", filepath.Join(dir, name)) {
				return []string{dir}
			}
			continue
		}
		children = append(children, filepath.Join(dir, name))
	}
	marked := false
	for _, child := range children {
		if hasShowMarker(child) || hasFilmMarker(child) {
			marked = true
			break
		}
	}
	if !marked {
		return []string{dir}
	}
	return children
}

func hasShowMarker(dir string) bool {
	if metadata.FindTVShowNFO(dir) != "" {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entryIsDir(dir, entry) && looksLikeSeasonDir(entry.Name()) {
			return true
		}
	}
	return false
}

func hasFilmMarker(dir string) bool {
	if metadata.FindMovieNFO(dir, "movie") != "" {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entryIsDir(dir, entry) || !mediatype.ShouldIndex("documentary", filepath.Join(dir, entry.Name())) {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if metadata.FindMovieNFO(dir, stem) != "" {
			return true
		}
	}
	return false
}

// Manual overrides always win, and a directory without a marker either way is a movie
func (r *Scanner) classifyDocumentaryDir(ctx context.Context, dir, override string, logf jobLogger) (string, error) {
	if override == "movie" || override == "series" {
		return override, nil
	}
	if hasShowMarker(dir) {
		return "series", nil
	}
	if hasFilmMarker(dir) {
		return "movie", nil
	}
	episodeLike := 0
	if err := walkIndexableFiles(ctx, "documentary", dir, logf, func(path string, _ os.FileInfo) {
		name := filepath.Base(path)
		if metadata.SeasonEpisodePattern.MatchString(name) || metadata.AltSeasonEpisodePattern.MatchString(name) {
			episodeLike++
		}
	}); err != nil {
		return "", err
	}
	if episodeLike >= 2 {
		return "series", nil
	}
	return "movie", nil
}

func (r *Scanner) loadKindOverrides(libraryID uuid.UUID) (map[string]string, error) {
	overrides := map[string]string{}
	rows, err := r.deps.DB.Query(`SELECT dir_path, kind FROM media_kind_overrides WHERE library_id = $1`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var dir, kind string
		if err := rows.Scan(&dir, &kind); err != nil {
			return nil, err
		}
		overrides[dir] = kind
	}
	return overrides, rows.Err()
}

// Carries the user data of the flat rows under dir over to the series row and drops the emptied rows. Idempotent
func (r *Scanner) adoptFlatMediaIntoSeries(ctx context.Context, library *models.Library, showPath string) (int, error) {
	dirRel := r.deps.RelativeFromMediaRoot(showPath)
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var seriesMediaID uuid.UUID
	if err := tx.QueryRow(`SELECT m.id FROM media m JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1 AND ts.root_path = $2`, library.ID, dirRel).Scan(&seriesMediaID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	rows, err := tx.Query(`SELECT mf.id, m.id FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND m.id <> $2 AND m.media_type IN `+mediatype.FilmSQL+`
		AND (mf.file_path = $3 OR mf.file_path LIKE $4 ESCAPE '\')`, library.ID, seriesMediaID, dirRel, database.PathPrefixPattern(dirRel))
	if err != nil {
		return 0, err
	}
	type fileRow struct{ id, mediaID uuid.UUID }
	var files []fileRow
	var sources []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for rows.Next() {
		var f fileRow
		if err := rows.Scan(&f.id, &f.mediaID); err != nil {
			rows.Close()
			return 0, err
		}
		files = append(files, f)
		if !seen[f.mediaID] {
			seen[f.mediaID] = true
			sources = append(sources, f.mediaID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, nil
	}
	if err := copyMediaMemberships(tx, sources, seriesMediaID); err != nil {
		return 0, err
	}
	for _, f := range files {
		if err := moveMediaFile(tx, f.id, f.mediaID, seriesMediaID); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM media WHERE id IN `+database.In(1, len(sources))+`
		AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id)`, database.Expand(nil, sources)...); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(sources), nil
}
