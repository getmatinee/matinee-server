// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stacks movies stored as several files, "Movie - part1" next to "Movie - part2", onto the row of the lowest part

package scanner

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sort"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// base is the stem the parts share once the marker is removed
type moviePartGroup struct {
	base  string
	files map[int]string
}

type moviePart struct {
	group *moviePartGroup
	index int
}

// Keyed by absolute path
type moviePartIndex map[string]moviePart

// Lone part-looking files stay their own item, as does a group whose numbers repeat
func groupMovieParts(paths []string) moviePartIndex {
	type candidate struct {
		path  string
		base  string
		index int
	}
	byStem := map[string][]candidate{}
	for _, path := range paths {
		name := filepath.Base(path)
		base, index, ok := metadata.SplitPartSuffix(strings.TrimSuffix(name, filepath.Ext(name)))
		if !ok {
			continue
		}
		key := filepath.Dir(path) + "\x00" + strings.ToLower(base)
		byStem[key] = append(byStem[key], candidate{path: path, base: base, index: index})
	}

	parts := moviePartIndex{}
	for _, members := range byStem {
		if len(members) < 2 {
			continue
		}
		files := map[int]string{}
		base := ""
		lowest := 0
		collision := false
		for _, member := range members {
			if _, dup := files[member.index]; dup {
				collision = true
				break
			}
			files[member.index] = member.path
			if lowest == 0 || member.index < lowest {
				lowest, base = member.index, member.base
			}
		}
		if collision {
			continue
		}
		group := &moviePartGroup{base: base, files: files}
		for index, path := range files {
			parts[path] = moviePart{group: group, index: index}
		}
	}
	return parts
}

// Distinct groups, so a scan walks each stacked movie once
func (parts moviePartIndex) groups() []*moviePartGroup {
	seen := map[*moviePartGroup]struct{}{}
	var groups []*moviePartGroup
	for _, part := range parts {
		if _, dup := seen[part.group]; dup {
			continue
		}
		seen[part.group] = struct{}{}
		groups = append(groups, part.group)
	}
	return groups
}

func (g *moviePartGroup) partNumbers() []int {
	numbers := make([]int, 0, len(g.files))
	for index := range g.files {
		numbers = append(numbers, index)
	}
	sort.Ints(numbers)
	return numbers
}

// Shared stem plus the extension of the first part, so every part derives the same title
func (g *moviePartGroup) titleStem() string {
	first := g.partNumbers()[0]
	return g.base + filepath.Ext(g.files[first])
}

func scannedFilePaths(files []scannedFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.path)
	}
	return paths
}

func (r *Scanner) groupRelativePaths(group *moviePartGroup) []string {
	paths := make([]string, 0, len(group.files))
	for _, index := range group.partNumbers() {
		paths = append(paths, r.deps.RelativeFromMediaRoot(filepath.Clean(group.files[index])))
	}
	return paths
}

// The lowest part decides while a group is still split across rows
func (r *Scanner) mediaOfStackedGroup(library *models.Library, group *moviePartGroup, exclude string) (uuid.UUID, bool) {
	var siblings []string
	for _, path := range r.groupRelativePaths(group) {
		if path != exclude {
			siblings = append(siblings, path)
		}
	}
	if len(siblings) == 0 {
		return uuid.Nil, false
	}
	var mediaID uuid.UUID
	err := r.deps.DB.QueryRow(`
		SELECT mf.media_id
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND mf.file_path IN `+database.In(2, len(siblings))+`
		ORDER BY COALESCE(mf.track_number, 9999), mf.file_path
		LIMIT 1
	`, database.Expand([]any{library.ID}, siblings)...).Scan(&mediaID)
	return mediaID, err == nil
}

// Groups that cannot be merged are reported and left for the next scan, and the others still go through
func (r *Scanner) mergeSplitMovieParts(library *models.Library, groups []*moviePartGroup, logf jobLogger) error {
	var failed error
	for _, group := range groups {
		if err := r.mergeMoviePartGroup(library, group, logf); err != nil {
			logf.Warnf("Could not stack the parts of %s: %v", group.titleStem(), err)
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// The rows holding the other parts hand over their files and user data and are then deleted
func (r *Scanner) mergeMoviePartGroup(library *models.Library, group *moviePartGroup, logf jobLogger) error {
	numberOf := map[string]int{}
	for _, index := range group.partNumbers() {
		numberOf[r.deps.RelativeFromMediaRoot(filepath.Clean(group.files[index]))] = index
	}

	type partRow struct {
		fileID  uuid.UUID
		mediaID uuid.UUID
		number  int
		track   sql.NullInt32
		title   string
		locked  bool
	}
	groupPaths := r.groupRelativePaths(group)
	tx, err := r.deps.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`
		SELECT mf.id, mf.media_id, mf.file_path, mf.track_number, m.title, m.metadata_locked
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND mf.file_path IN `+database.In(2, len(groupPaths))+`
	`, database.Expand([]any{library.ID}, groupPaths)...)
	if err != nil {
		return err
	}
	var found []partRow
	for rows.Next() {
		var row partRow
		var path string
		if err := rows.Scan(&row.fileID, &row.mediaID, &path, &row.track, &row.title, &row.locked); err != nil {
			rows.Close()
			return err
		}
		row.number = numberOf[path]
		found = append(found, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(found) == 0 {
		return nil
	}
	sort.Slice(found, func(i, j int) bool { return found[i].number < found[j].number })

	survivor := found[0]
	var stale []uuid.UUID
	seenStale := map[uuid.UUID]struct{}{}
	for _, row := range found {
		if !row.track.Valid || int(row.track.Int32) != row.number {
			// The media API orders a film's files by track_number
			if _, err := tx.Exec(`UPDATE media_files SET track_number = $2 WHERE id = $1`, row.fileID, row.number); err != nil {
				return err
			}
		}
		if row.mediaID == survivor.mediaID {
			continue
		}
		if err := moveMediaFile(tx, row.fileID, row.mediaID, survivor.mediaID); err != nil {
			return err
		}
		if _, dup := seenStale[row.mediaID]; !dup {
			seenStale[row.mediaID] = struct{}{}
			stale = append(stale, row.mediaID)
		}
	}

	title := guessTitleFromFilename(group.titleStem())
	if len(stale) > 0 {
		if err := copyMediaMemberships(tx, stale, survivor.mediaID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM media WHERE id IN `+database.In(1, len(stale))+`
			AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id)`, database.Expand(nil, stale)...); err != nil {
			return err
		}
	}
	if !survivor.locked && survivor.title != title && title != "" && metadata.StripPartMarkers(survivor.title) == title {
		if _, err := tx.Exec(`UPDATE media SET title = $2, metadata_status = 'pending', metadata_attempted_at = NULL, updated_at = NOW() WHERE id = $1`, survivor.mediaID, title); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(stale) > 0 {
		logf.Infof("Stacked %d parts of %s that earlier scans had split", len(found), title)
	}
	return nil
}
