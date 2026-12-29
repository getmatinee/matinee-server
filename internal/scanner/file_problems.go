// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The files of a library that need a person, because they cannot be read, their episode plays from another file or no episode number is in their name

package scanner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

type episodeKey struct {
	media           uuid.UUID
	season, episode int
}

// Sorted by path. Files gone from disk are not among them, since those have their own retention
func (r *Scanner) FileProblems(ctx context.Context, libraryID uuid.UUID) ([]models.FileProblem, error) {
	problems, err := r.indexedFileProblems(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	unnumbered, err := r.lastUnnumberedFiles(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	for _, path := range unnumbered {
		problems = append(problems, models.FileProblem{Kind: models.FileUnnumbered, Path: path})
	}
	slices.SortFunc(problems, func(a, b models.FileProblem) int { return cmp.Compare(a.Path, b.Path) })
	return problems, nil
}

func (r *Scanner) indexedFileProblems(ctx context.Context, libraryID uuid.UUID) ([]models.FileProblem, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.media_id, mf.file_path, TRUE
		FROM media_file_probes p
		JOIN media_files mf ON mf.id = p.media_file_id AND mf.file_size = p.file_size AND mf.mtime = p.mtime
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND p.unreadable AND mf.missing_since IS NULL
		UNION ALL
		SELECT mf.media_id, mf.file_path, FALSE
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.SeriesSQL+` AND mf.missing_since IS NULL AND `+withoutEpisodeSQL+`
		ORDER BY 3 DESC`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	problems := []models.FileProblem{}
	keys := map[string]episodeKey{}
	unreadable := map[string]bool{}
	for rows.Next() {
		var mediaID uuid.UUID
		var path string
		var broken bool
		if err := rows.Scan(&mediaID, &path, &broken); err != nil {
			return nil, err
		}
		switch {
		case broken:
			unreadable[path] = true
			problems = append(problems, models.FileProblem{Kind: models.FileUnreadable, Path: path})
		case unreadable[path] || len(filenameEpisodeNumbers(path)) == 0:
		default:
			problems = append(problems, models.FileProblem{Kind: models.FileDuplicate, Path: path})
			if season, episodes, ok := episodeSlotsFromPath(path); ok {
				keys[path] = episodeKey{mediaID, season, episodes[0]}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	playing, err := r.playingFiles(ctx, keys)
	if err != nil {
		return nil, err
	}
	for i := range problems {
		if key, ok := keys[problems[i].Path]; ok {
			problems[i].Plays = playing[key]
		}
	}
	return problems, nil
}

func (r *Scanner) playingFiles(ctx context.Context, keys map[string]episodeKey) (map[episodeKey]string, error) {
	playing := map[episodeKey]string{}
	seen := map[uuid.UUID]bool{}
	for _, key := range keys {
		if seen[key.media] {
			continue
		}
		seen[key.media] = true
		if err := r.addPlayingFiles(ctx, key.media, playing); err != nil {
			return nil, err
		}
	}
	return playing, nil
}

func (r *Scanner) addPlayingFiles(ctx context.Context, mediaID uuid.UUID, playing map[episodeKey]string) error {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT ts.season_number, te.episode_number, mf.file_path
		FROM tv_episodes te
		JOIN tv_seasons ts ON ts.id = te.season_id
		JOIN tv_series s ON s.id = ts.series_id
		JOIN media_files mf ON mf.id = te.media_file_id
		WHERE s.media_id = $1
	`, mediaID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		key := episodeKey{media: mediaID}
		var path string
		if err := rows.Scan(&key.season, &key.episode, &path); err != nil {
			return err
		}
		playing[key] = path
	}
	return rows.Err()
}

// The unnumbered files that the last completed scan of the library left
func (r *Scanner) lastUnnumberedFiles(ctx context.Context, libraryID uuid.UUID) ([]string, error) {
	var raw []byte
	err := r.deps.DB.QueryRowContext(ctx, `
		SELECT result FROM library_jobs
		WHERE library_id = $1 AND job_type = 'scan' AND status = 'completed' AND result IS NOT NULL
		ORDER BY completed_at DESC LIMIT 1
	`, libraryID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var stored storedScanResult
	return stored.UnnumberedFiles, json.Unmarshal(raw, &stored)
}

func (r *Scanner) tallyFileProblems(ctx context.Context, library *models.Library, tally *scanTally, logf jobLogger) {
	problems, err := r.indexedFileProblems(ctx, library.ID)
	var earlier []string
	if scope := scanScopeOf(ctx); err == nil && scope != nil {
		earlier, err = r.lastUnnumberedFiles(ctx, library.ID)
		earlier = slices.DeleteFunc(earlier, scope.coversRel)
	}
	if err != nil {
		if ctx.Err() == nil {
			logf.Warnf("Could not count the files with problems: %v", err)
		}
		return
	}
	tally.unnumbered = append(earlier, tally.unnumbered...)
	counts := models.FileProblemCounts{Unnumbered: len(tally.unnumbered)}
	for _, problem := range problems {
		if problem.Kind == models.FileUnreadable {
			counts.Unreadable++
		} else {
			counts.Duplicates++
		}
	}
	tally.problems = counts
	if counts != (models.FileProblemCounts{}) {
		logf.Infof("Files with problems: %d unreadable, %d duplicate, %d without an episode number", counts.Unreadable, counts.Duplicates, counts.Unnumbered)
	}
}
