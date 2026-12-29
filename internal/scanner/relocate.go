// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Follows files that moved between two scans, so their media_files row and everything keyed on its id survive the move

package scanner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// The mtime is in nanoseconds and only guards against the target changing before the row is written
type fileMove struct {
	id, mediaID uuid.UUID
	path        string
	size, mtime int64
}

type unknownFile struct {
	rel           string
	size, modNano int64
}

type proposedMove struct {
	source string
	move   fileMove
}

// Two missing rows claiming one destination are ambiguous even when their sampled bytes match
func uniqueMoves(proposed []proposedMove, logf jobLogger) map[string]fileMove {
	wanted := map[string]int{}
	for _, p := range proposed {
		wanted[p.move.path]++
	}
	moves := map[string]fileMove{}
	for _, p := range proposed {
		if wanted[p.move.path] != 1 {
			logf.Warnf("Not following %s, %s could be any of %d missing files", p.source, p.move.path, wanted[p.move.path])
			continue
		}
		moves[p.source] = p.move
	}
	return moves
}

// Runs before discovery, so a moved file is found under its known row instead of getting a fresh one
func (r *Scanner) relocateMovedFiles(ctx context.Context, library *models.Library, logf jobLogger) error {
	if r.shouldSkipMissingFileCleanup(library, logf) {
		return nil
	}
	known := r.loadKnownFiles(library.ID)
	scope := scanScopeOf(ctx)
	var missing []string
	for path, file := range known {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Files stamped by an earlier scan stay candidates, so a delete and a later add in another folder still pair up
		if !file.fingerprint.Valid || !(file.missing || scope.coversRel(path)) {
			continue
		}
		if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, path)); os.IsNotExist(err) {
			missing = append(missing, path)
		} else if err != nil {
			logf.Warnf("Keeping inaccessible file %s: %v", path, err)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	index, err := r.unknownFilesByFingerprint(ctx, library, known, missing, logf)
	if err != nil {
		return err
	}
	var proposed []proposedMove
	for _, path := range missing {
		kf := known[path]
		candidates := index[kf.fingerprint.String]
		if len(candidates) > 1 {
			logf.Warnf("Not following %s, %d new files could be it", path, len(candidates))
		}
		if len(candidates) != 1 {
			continue
		}
		file := candidates[0]
		proposed = append(proposed, proposedMove{source: path, move: fileMove{id: kf.id, mediaID: kf.mediaID, path: file.rel, size: file.size, mtime: file.modNano}})
	}
	moves := uniqueMoves(proposed, logf)
	if len(moves) == 0 {
		return nil
	}
	if err := r.applyFileMoves(ctx, library.ID, moves, logf); err != nil {
		return err
	}
	for old, file := range moves {
		logf.Debugf("Followed %s to %s", old, file.path)
	}
	if len(moves) > 0 {
		logf.Infof("Followed %d moved files to their new paths", len(moves))
	}
	return nil
}

func (r *Scanner) unknownFilesByFingerprint(ctx context.Context, library *models.Library, known map[string]knownMediaFile, missing []string, logf jobLogger) (map[string][]unknownFile, error) {
	index := map[string][]unknownFile{}
	sizes := map[int64]bool{}
	for _, path := range missing {
		sizes[known[path].fileSize.Int64] = true
	}
	seen := map[string]bool{}
	scope := scanScopeOf(ctx)
	var dirs []string
	for _, libraryPath := range library.Paths {
		dirs = append(dirs, scope.dirs(filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)))...)
	}
	for _, dir := range dirs {
		if err := walkIndexableFiles(ctx, library.LibraryType, dir, logf, func(path string, info os.FileInfo) {
			abs := filepath.Clean(path)
			rel := r.deps.RelativeFromMediaRoot(abs)
			if _, ok := known[rel]; ok || seen[rel] || !sizes[info.Size()] {
				return
			}
			seen[rel] = true
			fingerprint, err := fingerprintFile(ctx, abs)
			if err != nil {
				if ctx.Err() == nil {
					logf.Warnf("Could not fingerprint %s while looking for a moved file: %v", rel, err)
				}
				return
			}
			index[fingerprint.value] = append(index[fingerprint.value], unknownFile{rel: rel, size: fingerprint.size, modNano: fingerprint.mtime})
		}); err != nil {
			return nil, err
		}
	}
	return index, ctx.Err()
}

// One transaction that takes a moved show's root and season folders along, and drops a move whose files changed with a warning
func (r *Scanner) applyFileMoves(ctx context.Context, libraryID uuid.UUID, moves map[string]fileMove, logf jobLogger) error {
	for old, file := range moves {
		if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, old)); !os.IsNotExist(err) {
			logf.Warnf("Not following %s, the original path is back", old)
			delete(moves, old)
			continue
		}
		stat, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, file.path))
		if err != nil || stat.Size() != file.size || stat.ModTime().UnixNano() != file.mtime {
			logf.Warnf("Not following %s, %s changed during the scan", old, file.path)
			delete(moves, old)
		}
	}
	if len(moves) == 0 {
		return nil
	}
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// The files move first, so a show root is only rewritten from the moves that actually took
	for old, file := range moves {
		result, err := tx.ExecContext(ctx, `UPDATE media_files SET file_path = $2 WHERE id = $1 AND file_path = $3 AND media_id = $4`, file.id, file.path, old, file.mediaID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			logf.Warnf("Not following %s, its catalog row changed during the scan", old)
			delete(moves, old)
			continue
		}
		if namesAnotherEpisode(old, file.path) {
			for _, table := range []string{"tv_episodes", "tv_episode_parts"} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE media_file_id = $1`, file.id); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tv_episodes SET file_path = $2 WHERE media_file_id = $1`, file.id, file.path); err != nil {
			return err
		}
	}
	if len(moves) == 0 {
		return nil
	}
	if err := r.moveSeriesRoots(ctx, tx, libraryID, moves, logf); err != nil {
		return err
	}
	if err := r.moveArtwork(ctx, tx, moves); err != nil {
		return err
	}
	return tx.Commit()
}

// True for a corrected name, whose file the same scan has to file again
func namesAnotherEpisode(old, next string) bool {
	seasonOf := func(path string) (int, bool) {
		if folder := filepath.Base(filepath.Dir(path)); looksLikeSeasonDir(folder) {
			return parseSeasonNumber(folder), true
		}
		return seasonFromEpisodeFilename(filepath.Base(path))
	}
	was, is := filenameEpisodeNumbers(old), filenameEpisodeNumbers(next)
	if len(was) > 0 && len(is) > 0 && !slices.Equal(was, is) {
		return true
	}
	oldSeason, knewOld := seasonOf(old)
	season, knows := seasonOf(next)
	return knewOld && knows && oldSeason != season
}

// Shows follow their moved episodes only when all agree on one new root, otherwise discovery files them under a new show
func (r *Scanner) moveSeriesRoots(ctx context.Context, tx *sql.Tx, libraryID uuid.UUID, moves map[string]fileMove, logf jobLogger) error {
	rows, err := tx.QueryContext(ctx, `SELECT ts.id, ts.media_id, ts.root_path FROM tv_series ts JOIN media m ON m.id = ts.media_id WHERE m.library_id = $1`, libraryID)
	if err != nil {
		return err
	}
	type seriesRoot struct {
		mediaID uuid.UUID
		path    string
	}
	roots := map[uuid.UUID]seriesRoot{}
	for rows.Next() {
		var id, mediaID uuid.UUID
		var path sql.NullString
		if err := rows.Scan(&id, &mediaID, &path); err != nil {
			rows.Close()
			return err
		}
		if path.Valid {
			roots[id] = seriesRoot{mediaID: mediaID, path: path.String}
		}
	}
	rowErr := rows.Err()
	rows.Close()
	if rowErr != nil {
		return rowErr
	}
	for id, series := range roots {
		root := series.path
		if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, root)); !os.IsNotExist(err) {
			continue
		}
		newRoot := ""
		agreed := true
		for old, target := range moves {
			if target.mediaID != series.mediaID {
				continue
			}
			suffix, err := filepath.Rel(root, old)
			if err != nil || suffix == ".." || strings.HasPrefix(suffix, ".."+string(filepath.Separator)) {
				continue
			}
			if !strings.HasSuffix(target.path, string(filepath.Separator)+suffix) {
				agreed = false
				break
			}
			candidate := strings.TrimSuffix(target.path, string(filepath.Separator)+suffix)
			if newRoot != "" && newRoot != candidate {
				agreed = false
				break
			}
			newRoot = candidate
		}
		if newRoot == "" {
			continue
		}
		if !agreed {
			logf.Warnf("Not moving the show folder %s, its episodes went to different places", root)
			continue
		}
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tv_series ts JOIN media m ON m.id = ts.media_id
			WHERE m.library_id = $1 AND ts.root_path = $2 AND ts.id <> $3`, libraryID, newRoot, id).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			logf.Warnf("Not moving the show folder %s, another show already sits in %s", root, newRoot)
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tv_series SET root_path = $2 WHERE id = $1`, id, newRoot); err != nil {
			return err
		}
		seasonRows, err := tx.QueryContext(ctx, `SELECT id, folder_path FROM tv_seasons WHERE series_id = $1`, id)
		if err != nil {
			return err
		}
		seasons := map[uuid.UUID]string{}
		for seasonRows.Next() {
			var sid uuid.UUID
			var path sql.NullString
			if err := seasonRows.Scan(&sid, &path); err != nil {
				seasonRows.Close()
				return err
			}
			if path.Valid {
				seasons[sid] = path.String
			}
		}
		rowErr := seasonRows.Err()
		seasonRows.Close()
		if rowErr != nil {
			return rowErr
		}
		for sid, path := range seasons {
			suffix, err := filepath.Rel(root, path)
			if err != nil || suffix == ".." || strings.HasPrefix(suffix, ".."+string(filepath.Separator)) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tv_seasons SET folder_path = $2 WHERE id = $1`, sid, filepath.Join(newRoot, suffix)); err != nil {
				return err
			}
		}
	}
	return nil
}
