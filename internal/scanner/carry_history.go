// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Hands the watch history of a replaced file to the file that took over its identity by episode slot, provider id or track number

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

type mediaFileRef struct {
	id   uuid.UUID
	path string
}

// stays marks a source that is still on disk and only lost its episode
type historyCarry struct {
	from, to         uuid.UUID
	fromPath, toPath string
	identity         string
	stays            bool
}

const episodeIdentity = "episode number"

const withoutEpisodeSQL = `NOT EXISTS (SELECT 1 FROM tv_episodes te WHERE te.media_file_id = mf.id)
	AND NOT EXISTS (SELECT 1 FROM tv_episode_parts tp WHERE tp.media_file_id = mf.id)`

// Runs once discovery and matching have filed the replacement beside the missing file
func (r *Scanner) carryHistoryToReplacedFiles(ctx context.Context, library *models.Library, logf jobLogger) {
	if r.shouldSkipMissingFileCleanup(library, logf) {
		return
	}
	carries, err := r.replacementCarries(ctx, library)
	if err != nil {
		if ctx.Err() == nil {
			logf.Warnf("Could not look for replaced files: %v", err)
		}
		return
	}
	for _, carry := range uniqueCarries(carries) {
		if ctx.Err() != nil {
			return
		}
		moved, err := r.applyHistoryCarry(ctx, carry)
		if err != nil {
			logf.Warnf("Could not carry the watch history of %s to %s: %v", carry.fromPath, carry.toPath, err)
			continue
		}
		if moved {
			logf.Infof("Carried the watch history of %s to %s, matched by the %s", carry.fromPath, carry.toPath, carry.identity)
		}
	}
	if !mediatype.IsAudioLibrary(library.LibraryType) {
		removed, err := r.removeSupersededEpisodeFiles(ctx, library)
		if err != nil && ctx.Err() == nil {
			logf.Warnf("Could not remove replaced episode files: %v", err)
		}
		if removed > 0 {
			logf.Infof("Removed %d episode files that other files replaced", removed)
		}
	}
}

// Rows nothing references whose every episode another present file of the series now plays, so the retention period has nothing left to keep
func (r *Scanner) removeSupersededEpisodeFiles(ctx context.Context, library *models.Library) (int, error) {
	const unreferenced = `mf.missing_since IS NOT NULL
		AND ` + withoutEpisodeSQL + `
		AND NOT EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_file_id = mf.id)
		AND NOT EXISTS (SELECT 1 FROM play_events pe WHERE pe.media_file_id = mf.id)
		AND NOT EXISTS (SELECT 1 FROM playlist_tracks pt WHERE pt.media_file_id = mf.id)
		AND NOT EXISTS (SELECT 1 FROM favorite_tracks ft WHERE ft.media_file_id = mf.id)
		AND NOT EXISTS (SELECT 1 FROM playback_stops st WHERE st.media_file_id = mf.id)`
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.media_id, mf.file_path
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.SeriesSQL+` AND `+unreferenced, library.ID)
	if err != nil {
		return 0, err
	}
	var candidates []mediaFileRef
	var mediaOf []uuid.UUID
	for rows.Next() {
		var ref mediaFileRef
		var mediaID uuid.UUID
		if err := rows.Scan(&ref.id, &mediaID, &ref.path); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, ref)
		mediaOf = append(mediaOf, mediaID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	removed := 0
	for i, file := range candidates {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		season, episodes, ok := episodeSlotsFromPath(file.path)
		if !ok {
			continue
		}
		if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, file.path)); !os.IsNotExist(err) {
			continue
		}
		taken := true
		var successor uuid.UUID
		for _, episode := range episodes {
			var holderID uuid.UUID
			var holder string
			err := r.deps.DB.QueryRowContext(ctx, `
				SELECT dst.id, dst.file_path
				FROM tv_episodes te
				JOIN tv_seasons ts ON ts.id = te.season_id
				JOIN tv_series s ON s.id = ts.series_id
				JOIN media_files dst ON dst.id = te.media_file_id
				WHERE s.media_id = $1 AND ts.season_number = $2 AND te.episode_number = $3
				  AND dst.id <> $4 AND dst.missing_since IS NULL
			`, mediaOf[i], season, episode, file.id).Scan(&holderID, &holder)
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return removed, err
				}
				taken = false
				break
			}
			if info, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, holder)); err != nil || !info.Mode().IsRegular() {
				taken = false
				break
			}
			if successor == uuid.Nil {
				successor = holderID
			}
		}
		if !taken {
			continue
		}
		gone, err := r.dropReplacedFile(ctx, file.id, successor, unreferenced)
		if err != nil {
			return removed, err
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

func (r *Scanner) dropReplacedFile(ctx context.Context, fileID, successor uuid.UUID, unreferenced string) (bool, error) {
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := recordReplacement(ctx, tx, fileID, successor); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM media_files WHERE id = $1 AND EXISTS (
		SELECT 1 FROM media_files mf WHERE mf.id = $1 AND `+unreferenced+`)`, fileID)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

func (r *Scanner) replacementCarries(ctx context.Context, library *models.Library) ([]historyCarry, error) {
	if mediatype.IsAudioLibrary(library.LibraryType) {
		carries, err := r.trackNumberCarries(ctx, library)
		if err != nil {
			return nil, err
		}
		duplicates, err := r.albumIDCarries(ctx, library)
		if err != nil {
			return nil, err
		}
		return append(carries, duplicates...), nil
	}
	carries, err := r.episodeSlotCarries(ctx, library)
	if err != nil {
		return nil, err
	}
	matched, err := r.providerIDCarries(ctx, library)
	if err != nil {
		return nil, err
	}
	return append(carries, matched...), nil
}

// One transaction per pair, and reports whether anything was left to move
func (r *Scanner) applyHistoryCarry(ctx context.Context, carry historyCarry) (bool, error) {
	if _, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, carry.fromPath)); !os.IsNotExist(err) && (err != nil || !carry.stays) {
		return false, err
	}
	if info, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, carry.toPath)); err != nil {
		return false, err
	} else if !info.Mode().IsRegular() {
		return false, nil
	}
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var sourceMedia, targetMedia uuid.UUID
	var sourceType string
	var sourceLocked bool
	err = tx.QueryRowContext(ctx, `
 SELECT src.media_id, dst.media_id, sm.media_type, sm.metadata_locked
 FROM media_files src JOIN media_files dst ON dst.id = $2
 JOIN media sm ON sm.id = src.media_id JOIN media dm ON dm.id = dst.media_id
 WHERE src.id = $1 AND (src.missing_since IS NOT NULL OR $5) AND dst.missing_since IS NULL
   AND src.file_path = $3 AND dst.file_path = $4
   AND sm.library_id = dm.library_id AND sm.media_type = dm.media_type
 `+database.SQLDialect().LockRowClause(), carry.from, carry.to, carry.fromPath, carry.toPath, carry.stays).
		Scan(&sourceMedia, &targetMedia, &sourceType, &sourceLocked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	retiredMedia, keptMedia := sourceMedia, targetMedia
	if sourceMedia != targetMedia && !mediatype.IsSeries(sourceType) && !mediatype.IsAlbum(sourceType) {
		var sourceFiles, targetFiles int
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM media_files WHERE media_id = $1),
			(SELECT COUNT(*) FROM media_files WHERE media_id = $2)`, sourceMedia, targetMedia).
			Scan(&sourceFiles, &targetFiles); err != nil {
			return false, err
		}
		if sourceFiles != 1 || targetFiles != 1 {
			return false, nil
		}
		if sourceLocked {
			if err := moveMediaFile(tx, carry.to, targetMedia, sourceMedia); err != nil {
				return false, err
			}
			retiredMedia, keptMedia = targetMedia, sourceMedia
		}
	}
	moved, err := carryFileHistory(ctx, tx, carry.from, carry.to)
	if err != nil {
		return false, err
	}
	if err := recordReplacement(ctx, tx, carry.from, carry.to); err != nil {
		return false, err
	}
	if carry.stays {
		return moved > 0, tx.Commit()
	}
	for _, query := range []string{
		`INSERT INTO playlist_tracks (playlist_id, media_file_id, position, source, external_id, added_at)
   SELECT playlist_id, $2, position, source, external_id, added_at FROM playlist_tracks WHERE media_file_id = $1
   ON CONFLICT DO NOTHING`,
		`INSERT INTO favorite_tracks (user_id, media_file_id, added_at)
   SELECT user_id, $2, added_at FROM favorite_tracks WHERE media_file_id = $1 ON CONFLICT DO NOTHING`,
	} {
		result, err := tx.ExecContext(ctx, query, carry.from, carry.to)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		moved += count
	}
	// Deleting the old file below drops its entry from every playlist that held it
	if _, err := tx.ExecContext(ctx, `UPDATE playlists SET updated_at = NOW()
		WHERE id IN (SELECT playlist_id FROM playlist_tracks WHERE media_file_id = $1)`, carry.from); err != nil {
		return false, err
	}
	if retiredMedia != keptMedia {
		if err := copyMediaMemberships(tx, []uuid.UUID{retiredMedia}, keptMedia); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO series_track_prefs
			(user_id, series_media_id, audio_language, subtitle_language, updated_at)
			SELECT user_id, $2, audio_language, subtitle_language, updated_at FROM series_track_prefs WHERE series_media_id = $1
			ON CONFLICT DO NOTHING`, retiredMedia, keptMedia); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tv_episodes WHERE media_file_id = $1`, carry.from); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tv_seasons SET episode_count = (SELECT COUNT(*) FROM tv_episodes WHERE season_id = tv_seasons.id)
		WHERE series_id IN (SELECT id FROM tv_series WHERE media_id = $1)`, sourceMedia); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_files WHERE id = $1`, carry.from); err != nil {
		return false, err
	}
	if retiredMedia != keptMedia && !mediatype.IsSeries(sourceType) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM media WHERE id = $1
			AND NOT EXISTS (SELECT 1 FROM media_files WHERE media_id = media.id)`, retiredMedia); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if carry.identity != episodeIdentity {
		scanTallyOf(ctx).replacedBy(carry.from, true)
	}
	return moved > 0, nil
}

// Two rows for one file, or two files for one row, would be a guess and carry nothing over
func uniqueCarries(carries []historyCarry) []historyCarry {
	var deduped []historyCarry
	seen := map[[2]uuid.UUID]struct{}{}
	sources := map[uuid.UUID]int{}
	targets := map[uuid.UUID]int{}
	for _, carry := range carries {
		pair := [2]uuid.UUID{carry.from, carry.to}
		if _, ok := seen[pair]; ok {
			continue
		}
		seen[pair] = struct{}{}
		deduped = append(deduped, carry)
		sources[carry.from]++
		targets[carry.to]++
	}
	var kept []historyCarry
	for _, carry := range deduped {
		if sources[carry.from] == 1 && (targets[carry.to] == 1 || carry.identity == episodeIdentity) {
			kept = append(kept, carry)
		}
	}
	return kept
}

// Files of a series that no episode plays any longer, newest first, so the state of the version watched last is the one that moves
func (r *Scanner) episodeSlotCarries(ctx context.Context, library *models.Library) ([]historyCarry, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, mf.media_id, mf.missing_since IS NULL
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1
		  AND m.media_type IN `+mediatype.SeriesSQL+`
		  AND `+withoutEpisodeSQL+`
		  AND (mf.missing_since IS NOT NULL
		    OR NOT EXISTS (SELECT 1 FROM replaced_files rf WHERE rf.old_file_id = mf.id)
		    OR EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_file_id = mf.id)
		    OR EXISTS (SELECT 1 FROM play_events pe WHERE pe.media_file_id = mf.id))
		ORDER BY mf.created_at DESC, mf.file_path`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type orphan struct {
		file    mediaFileRef
		mediaID uuid.UUID
		present bool
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.file.id, &o.file.path, &o.mediaID, &o.present); err != nil {
			return nil, err
		}
		orphans = append(orphans, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var carries []historyCarry
	for _, o := range orphans {
		target, err := r.successorOfEpisodeFile(ctx, o.mediaID, o.file)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		carries = append(carries, historyCarry{
			from: o.file.id, to: target.id,
			fromPath: o.file.path, toPath: target.path,
			identity: episodeIdentity, stays: o.present,
		})
	}
	return carries, nil
}

// The file that plays exactly the episodes the old one was named for, and the same part of them when the episode is split
func (r *Scanner) successorOfEpisodeFile(ctx context.Context, mediaID uuid.UUID, old mediaFileRef) (mediaFileRef, error) {
	var target mediaFileRef
	season, episodes, ok := episodeSlotsFromPath(old.path)
	if !ok {
		return target, sql.ErrNoRows
	}
	_, part := splitEpisodePart(old.path)
	if part > 1 {
		err := r.deps.DB.QueryRowContext(ctx, `
			SELECT dst.id, dst.file_path
			FROM tv_episode_parts tp
			JOIN tv_episodes te ON te.id = tp.episode_id
			JOIN tv_seasons ts ON ts.id = te.season_id
			JOIN tv_series s ON s.id = ts.series_id
			JOIN media_files dst ON dst.id = tp.media_file_id
			WHERE s.media_id = $1 AND ts.season_number = $2 AND te.episode_number = $3 AND tp.part_number = $4
			  AND dst.id <> $5 AND dst.missing_since IS NULL
		`, mediaID, season, episodes[0], part, old.id).Scan(&target.id, &target.path)
		if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	err := r.deps.DB.QueryRowContext(ctx, `
		SELECT dst.id, dst.file_path
		FROM tv_episodes te
		JOIN tv_seasons ts ON ts.id = te.season_id
		JOIN tv_series s ON s.id = ts.series_id
		JOIN media_files dst ON dst.id = te.media_file_id
		WHERE s.media_id = $1 AND ts.season_number = $2 AND te.episode_number = $3
		  AND dst.id <> $4 AND dst.missing_since IS NULL
		  AND (SELECT COUNT(*) FROM tv_episodes ep WHERE ep.media_file_id = dst.id) = $5
		  AND NOT EXISTS (SELECT 1 FROM tv_episodes ep JOIN tv_seasons es ON es.id = ep.season_id
		    WHERE ep.media_file_id = dst.id AND (es.season_number <> $2 OR ep.episode_number NOT IN `+database.In(6, len(episodes))+`))
	`, database.Expand([]any{mediaID, season, episodes[0], old.id, len(episodes)}, episodes)...).Scan(&target.id, &target.path)
	if err != nil {
		return target, err
	}
	// Positions in one part say nothing about another part or about the whole episode
	if _, theirs := splitEpisodePart(target.path); part != theirs && (part > 1 || theirs > 1) {
		return target, sql.ErrNoRows
	}
	return target, nil
}

// Items whose files all went missing while another item matched the same provider id were refiled under a new name
func (r *Scanner) providerIDCarries(ctx context.Context, library *models.Library) ([]historyCarry, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT gone.id, taken.id, gone.media_type
		FROM media gone
		JOIN media taken ON taken.library_id = gone.library_id AND taken.id <> gone.id
		     AND taken.media_type = gone.media_type
		     AND ((gone.tmdb_id > 0 AND taken.tmdb_id = gone.tmdb_id)
		       OR (gone.imdb_id IS NOT NULL AND gone.imdb_id <> '' AND taken.imdb_id = gone.imdb_id))
		WHERE gone.library_id = $1
		  AND (gone.tmdb_id IS NULL OR taken.tmdb_id IS NULL OR gone.tmdb_id = taken.tmdb_id)
          AND (COALESCE(gone.imdb_id, '') = '' OR COALESCE(taken.imdb_id, '') = '' OR gone.imdb_id = taken.imdb_id)
          AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = gone.id AND mf.missing_since IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = gone.id AND mf.missing_since IS NULL)
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = taken.id AND mf.missing_since IS NULL)
	`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pairs := map[uuid.UUID][]uuid.UUID{}
	types := map[uuid.UUID]string{}
	var order []uuid.UUID
	for rows.Next() {
		var gone, taken uuid.UUID
		var kind string
		if err := rows.Scan(&gone, &taken, &kind); err != nil {
			return nil, err
		}
		if _, seen := pairs[gone]; !seen {
			order = append(order, gone)
		}
		pairs[gone] = append(pairs[gone], taken)
		types[gone] = kind
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var carries []historyCarry
	for _, gone := range order {
		if len(pairs[gone]) != 1 {
			continue
		}
		left, err := r.filesOfItem(ctx, gone, `mf.missing_since IS NOT NULL`)
		if err != nil {
			return nil, err
		}
		arrived, err := r.filesOfItem(ctx, pairs[gone][0], `mf.missing_since IS NULL`)
		if err != nil {
			return nil, err
		}
		carries = append(carries, pairReplacementFiles(left, arrived, mediatype.IsSeries(types[gone]), "provider id")...)
	}
	return carries, nil
}

// Path order, so both sides of a pairing are read the same way
func (r *Scanner) filesOfItem(ctx context.Context, mediaID uuid.UUID, condition string) ([]mediaFileRef, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path FROM media_files mf
		WHERE mf.media_id = $1 AND `+condition+`
		ORDER BY mf.file_path
	`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []mediaFileRef
	for rows.Next() {
		var file mediaFileRef
		if err := rows.Scan(&file.id, &file.path); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

var titleNumberPattern = regexp.MustCompile(`\d+`)

// Two films can share one provider id after a wrong match, and their names still tell a sequel or a remake apart
func namesAnotherFilm(a, b string) bool {
	yearA, yearB := yearFromBasename(a), yearFromBasename(b)
	if yearA != nil && yearB != nil && *yearA != *yearB {
		return true
	}
	titleA, _ := metadata.ParseReleaseName(strings.TrimSuffix(filepath.Base(a), filepath.Ext(a)))
	titleB, _ := metadata.ParseReleaseName(strings.TrimSuffix(filepath.Base(b), filepath.Ext(b)))
	return !slices.Equal(titleNumberPattern.FindAllString(titleA, -1), titleNumberPattern.FindAllString(titleB, -1))
}

// Films need one file on each side. Series always require matching episode slots
func pairReplacementFiles(gone, taken []mediaFileRef, series bool, identity string) []historyCarry {
	if len(gone) == 0 || len(taken) == 0 {
		return nil
	}
	if !series && len(gone) == 1 && len(taken) == 1 && !namesAnotherFilm(gone[0].path, taken[0].path) {
		return []historyCarry{{
			from: gone[0].id, to: taken[0].id,
			fromPath: gone[0].path, toPath: taken[0].path,
			identity: identity,
		}}
	}
	if !series {
		return nil
	}
	slots := map[string][]mediaFileRef{}
	for _, file := range taken {
		season, episodes, ok := episodeSlotsFromPath(file.path)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d/%v", season, episodes)
		slots[key] = append(slots[key], file)
	}
	var carries []historyCarry
	for _, file := range gone {
		season, episodes, ok := episodeSlotsFromPath(file.path)
		if !ok {
			continue
		}
		targets := slots[fmt.Sprintf("%d/%v", season, episodes)]
		if len(targets) != 1 {
			continue
		}
		target := targets[0]
		carries = append(carries, historyCarry{
			from: file.id, to: target.id,
			fromPath: file.path, toPath: target.path,
			identity: identity,
		})
	}
	return carries
}

// Tracks that went missing while the album gained a file of the same disc and track number were re-encoded in place
func (r *Scanner) trackNumberCarries(ctx context.Context, library *models.Library) ([]historyCarry, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, dst.id, dst.file_path
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		JOIN media_files dst ON dst.media_id = mf.media_id AND dst.id <> mf.id
		     AND dst.missing_since IS NULL
		     AND dst.track_number = mf.track_number
		     AND COALESCE(dst.disc_number, 1) = COALESCE(mf.disc_number, 1)
		WHERE m.library_id = $1
		  AND m.media_type IN `+mediatype.AudioSQL+`
		  AND mf.missing_since IS NOT NULL
		  AND mf.track_number > 0`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var carries []historyCarry
	for rows.Next() {
		carry := historyCarry{identity: "track number"}
		if err := rows.Scan(&carry.from, &carry.fromPath, &carry.to, &carry.toPath); err != nil {
			return nil, err
		}
		carries = append(carries, carry)
	}
	return carries, rows.Err()
}

// Albums whose files are all gone while another album carries the same catalog id are the deleted copy, and the remaining copy takes the history
func (r *Scanner) albumIDCarries(ctx context.Context, library *models.Library) ([]historyCarry, error) {
	var sameID []string
	for _, column := range metadata.AlbumIDColumns {
		sameID = append(sameID, fmt.Sprintf("(COALESCE(gone.%s, '') <> '' AND taken.%s = gone.%s)", column.Column, column.Column, column.Column))
	}
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT gone.id, taken.id
		FROM media gone
		JOIN media taken ON taken.library_id = gone.library_id AND taken.id <> gone.id
		     AND taken.media_type = gone.media_type
		     AND (`+strings.Join(sameID, " OR ")+`)
		WHERE gone.library_id = $1
		  AND gone.media_type IN `+mediatype.AudioSQL+`
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = gone.id AND mf.missing_since IS NOT NULL)
		  AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = gone.id AND mf.missing_since IS NULL)
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = taken.id AND mf.missing_since IS NULL)
	`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pairs := map[uuid.UUID][]uuid.UUID{}
	var order []uuid.UUID
	for rows.Next() {
		var gone, taken uuid.UUID
		if err := rows.Scan(&gone, &taken); err != nil {
			return nil, err
		}
		if _, seen := pairs[gone]; !seen {
			order = append(order, gone)
		}
		pairs[gone] = append(pairs[gone], taken)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var carries []historyCarry
	for _, gone := range order {
		if len(pairs[gone]) != 1 {
			continue
		}
		left, err := r.albumTracks(ctx, gone, `mf.missing_since IS NOT NULL`)
		if err != nil {
			return nil, err
		}
		arrived, err := r.albumTracks(ctx, pairs[gone][0], `mf.missing_since IS NULL`)
		if err != nil {
			return nil, err
		}
		for slot, file := range left {
			target, ok := arrived[slot]
			if !ok {
				continue
			}
			carries = append(carries, historyCarry{
				from: file.id, to: target.id,
				fromPath: file.path, toPath: target.path,
				identity: "catalog id",
			})
		}
	}
	return carries, nil
}

// Keyed by disc and track number, and a slot two files claim is dropped since nothing says whose history it is
func (r *Scanner) albumTracks(ctx context.Context, mediaID uuid.UUID, condition string) (map[[2]int]mediaFileRef, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, COALESCE(mf.disc_number, 1), COALESCE(mf.track_number, 0)
		FROM media_files mf WHERE mf.media_id = $1 AND `+condition, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tracks := map[[2]int]mediaFileRef{}
	contested := map[[2]int]bool{}
	for rows.Next() {
		var file mediaFileRef
		var disc, track int
		if err := rows.Scan(&file.id, &file.path, &disc, &track); err != nil {
			return nil, err
		}
		if track <= 0 {
			continue
		}
		slot := [2]int{disc, track}
		if _, seen := tracks[slot]; seen {
			contested[slot] = true
			continue
		}
		tracks[slot] = file
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for slot := range contested {
		delete(tracks, slot)
	}
	return tracks, nil
}

// The slot a replacement has to occupy to inherit the history
func episodeSlotsFromPath(rel string) (int, []int, bool) {
	numbers := filenameEpisodeNumbers(rel)
	if len(numbers) == 0 {
		return 0, nil, false
	}
	base := filepath.Base(rel)
	season, ok := seasonFromEpisodeFilename(base)
	if !ok {
		directory := filepath.Base(filepath.Dir(rel))
		if !isSpecialsDirName(directory) && !seasonDirPattern.MatchString(directory) && !shortSeasonPattern.MatchString(strings.TrimSpace(directory)) {
			return 0, nil, false
		}
		season = parseSeasonNumber(directory)
	}
	return season, numbers, true
}
