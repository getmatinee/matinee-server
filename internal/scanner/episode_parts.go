// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Which episode a file names, which file plays an episode when several name it, and the parts of an episode that is split across files

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

type slotFile struct {
	path    string
	size    int64
	created time.Time
}

// Two files that one scan or one copy brought in arrive closer together than this, and neither replaces the other
const arrivedTogether = 10 * time.Minute

// An episode number in the filename comes first, then the newest file, then the larger one
func takesEpisodeSlot(file, holder slotFile, episode int) bool {
	if mine, theirs := namedForEpisode(file.path, episode), namedForEpisode(holder.path, episode); mine != theirs {
		return mine
	}
	if !file.created.IsZero() && !holder.created.IsZero() {
		if apart := file.created.Sub(holder.created); apart > arrivedTogether || apart < -arrivedTogether {
			return apart > 0
		}
	}
	return file.size > holder.size
}

// Whether two filenames both name episodes and share none
func namedApart(a, b string) bool {
	first, second := filenameEpisodeNumbers(a), filenameEpisodeNumbers(b)
	return len(first) > 0 && len(second) > 0 && !slices.ContainsFunc(first, func(n int) bool { return slices.Contains(second, n) })
}

// The files of one folder that may hold an episode, without the later parts of one
type episodeFolder struct {
	path        string
	listed      map[string]struct{}
	names       []string
	compared    bool
	contradicts bool
}

func (f *episodeFolder) listing() map[string]struct{} {
	if f == nil {
		return nil
	}
	return f.listed
}

func (f *episodeFolder) goesByName() bool {
	return f != nil && f.contradicts
}

// Some tools take 1080p for the episode number. NFO files that disagree with the filenames are not trusted
func (f *episodeFolder) compareSidecars() bool {
	if f == nil || f.compared {
		return f.goesByName()
	}
	f.compared = true
	type claim struct{ season, episode int }
	claims := map[claim]string{}
	for _, name := range f.names {
		path := filepath.Join(f.path, name)
		if len(filenameEpisodeNumbers(path)) == 0 {
			continue
		}
		metas, err := metadata.ReadEpisodeNFO(strings.TrimSuffix(path, filepath.Ext(path)) + ".nfo")
		if err != nil {
			continue
		}
		season, _ := seasonFromEpisodeFilename(name)
		for _, episode := range parseEpisodeNumbers(metas, path) {
			other, taken := claims[claim{season, episode}]
			if taken && namedApart(path, other) {
				f.contradicts = true
				return true
			}
			claims[claim{season, episode}] = path
		}
	}
	return false
}

var episodePartPattern = regexp.MustCompile(`(?i)(?:^|[\s._(\[-])(?:part|pt|teil|partie|parte|cd|disc|disk|dvd)[\s._-]*0*(\d{1,2})(?:[\s._)\]-]|$)`)

func lowerStem(path string) string {
	name := filepath.Base(path)
	return strings.ToLower(name[:len(name)-len(filepath.Ext(name))])
}

// Where the part marker starts and ends and where its digits do, or nil. A part in the name of the show itself does not count
func partMark(stem string) []int {
	for _, pattern := range []*regexp.Regexp{metadata.SeasonEpisodePattern, metadata.AltSeasonEpisodePattern} {
		loc := pattern.FindStringIndex(stem)
		if loc == nil {
			continue
		}
		mark := episodePartPattern.FindStringSubmatchIndex(stem[loc[1]:])
		for i := range mark {
			mark[i] += loc[1]
		}
		return mark
	}
	return nil
}

// The part a filename states behind its episode number, or 0, and the name without it
func splitEpisodePart(path string) (string, int) {
	stem := lowerStem(path)
	mark := partMark(stem)
	if mark == nil {
		return stem, 0
	}
	return stem[:mark[0]] + " " + stem[mark[1]:], parseIntSafe(stem[mark[2]:mark[3]])
}

// firsts are the files that may hold the episode, relative to the media root
type episodePart struct {
	path   string
	number int
	firsts []string
}

// Files of one folder that name the same episodes but different parts, without those of the lowest part, which compete for the episode like any other file
func (r *Scanner) laterEpisodeParts(folder string, names []string, known map[string]knownMediaFile) map[string]episodePart {
	groups := map[string]map[int][]string{}
	for _, name := range names {
		_, number := splitEpisodePart(name)
		season, _ := seasonFromEpisodeFilename(name)
		key := fmt.Sprintf("%d/%v", season, filenameEpisodeNumbers(filepath.Join(folder, name)))
		if groups[key] == nil {
			groups[key] = map[int][]string{}
		}
		groups[key][number] = append(groups[key][number], name)
	}
	later := map[string]episodePart{}
	for _, numbers := range groups {
		if len(numbers[1]) == 0 {
			numbers[1] = unmarkedFirstParts(numbers)
		}
		delete(numbers, 0)
		if len(numbers[1]) == 0 {
			delete(numbers, 1)
		}
		if len(numbers) < 2 {
			continue
		}
		lowest := 0
		for number := range numbers {
			if lowest == 0 || number < lowest {
				lowest = number
			}
		}
		firsts := map[string][]string{}
		for _, name := range numbers[lowest] {
			stem, _ := splitEpisodePart(name)
			firsts[stem] = append(firsts[stem], r.deps.RelativeFromMediaRoot(filepath.Join(folder, name)))
		}
		for number, files := range numbers {
			if number != lowest {
				r.pairLaterPart(folder, number, files, firsts, known, later)
			}
		}
	}
	return later
}

// Files that carry the name a later part has in front of its marker, which makes them the first part nobody marked
func unmarkedFirstParts(numbers map[int][]string) []string {
	heads := map[string]bool{}
	for number, names := range numbers {
		if number < 2 {
			continue
		}
		for _, name := range names {
			stem := lowerStem(name)
			heads[strings.TrimRight(stem[:partMark(stem)[0]], " ._-([")] = true
		}
	}
	var firsts []string
	for _, name := range numbers[0] {
		if heads[mediatype.TrimCodecTag(lowerStem(name))] {
			firsts = append(firsts, name)
		}
	}
	return firsts
}

// Chapters that share an episode number keep their own second part, and the best file follows the first parts no name matches
func (r *Scanner) pairLaterPart(folder string, number int, files []string, firsts map[string][]string, known map[string]knownMediaFile, later map[string]episodePart) {
	named := map[string][]string{}
	for _, name := range files {
		stem, _ := splitEpisodePart(name)
		named[stem] = append(named[stem], name)
		later[name] = episodePart{path: filepath.Join(folder, name), number: number}
	}
	best := make([]string, 0, len(named))
	for _, stem := range slices.Sorted(maps.Keys(named)) {
		name := r.bestSlotFile(folder, named[stem], known)
		part := later[name]
		part.firsts = append(part.firsts, firsts[stem]...)
		later[name] = part
		best = append(best, name)
	}
	name := r.bestSlotFile(folder, best, known)
	part := later[name]
	for stem, paths := range firsts {
		if len(named[stem]) == 0 {
			part.firsts = append(part.firsts, paths...)
		}
	}
	later[name] = part
}

func (r *Scanner) bestSlotFile(folder string, names []string, known map[string]knownMediaFile) string {
	best := names[0]
	describe := func(name string) slotFile {
		path := filepath.Join(folder, name)
		file := slotFile{path: path, created: time.Now()}
		if info, err := os.Stat(path); err == nil {
			file.size = info.Size()
		}
		if kf, ok := known[r.deps.RelativeFromMediaRoot(path)]; ok {
			file.created = kf.created.Time
		}
		return file
	}
	for _, name := range names[1:] {
		numbers := filenameEpisodeNumbers(filepath.Join(folder, name))
		if len(numbers) > 0 && takesEpisodeSlot(describe(name), describe(best), numbers[0]) {
			best = name
		}
	}
	return best
}

// Links a later part to the episode its first part plays, and leaves it unlinked when a whole file or a better copy plays that episode
func (r *Scanner) indexEpisodePart(ctx context.Context, seriesMediaID uuid.UUID, part episodePart, logf jobLogger, known map[string]knownMediaFile) error {
	relative := r.deps.RelativeFromMediaRoot(part.path)
	info, err := os.Stat(part.path)
	if err != nil {
		return err
	}
	kf, wasKnown := known[relative]
	settled := wasKnown && kf.mediaID == seriesMediaID && kf.probed && kf.unchanged(info.Size(), info.ModTime().Unix())
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	fileID, err := r.ensureSeriesMediaFile(tx, seriesMediaID, part.path, info, known)
	if err != nil {
		return err
	}
	var episodeID uuid.NullUUID
	if len(part.firsts) > 0 {
		err := tx.QueryRowContext(ctx, `
			SELECT te.id FROM tv_episodes te JOIN media_files mf ON mf.id = te.media_file_id
			WHERE mf.media_id = $1 AND mf.file_path IN `+database.In(2, len(part.firsts))+`
			ORDER BY te.episode_number LIMIT 1
		`, database.Expand([]any{seriesMediaID}, part.firsts)...).Scan(&episodeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var linked uuid.NullUUID
	var number int
	if err := tx.QueryRowContext(ctx, `SELECT episode_id, part_number FROM tv_episode_parts WHERE media_file_id = $1`, fileID).Scan(&linked, &number); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if linked != episodeID || (linked.Valid && number != part.number) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tv_episode_parts WHERE media_file_id = $1`, fileID); err != nil {
			return err
		}
		if episodeID.Valid {
			if err := claimFile(ctx, tx, fileID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM tv_episodes WHERE media_file_id = $1`, fileID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO tv_episode_parts (media_file_id, episode_id, part_number) VALUES ($1, $2, $3)`, fileID, episodeID, part.number); err != nil {
				return err
			}
			logf.Infof("%s follows as part %d of its episode", part.path, part.number)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if settled {
		return nil
	}
	if !wasKnown {
		scanTallyOf(ctx).added++
	}
	if _, err := r.probeAndStoreTracks(ctx, fileID, part.path); err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	return nil
}

// The file plays under its own id again, so no other file answers for it any longer
func claimFile(ctx context.Context, tx *sql.Tx, fileID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM replaced_files WHERE old_file_id = $1`, fileID)
	return err
}

// Everything that pointed at the old file follows, so a file replaced twice still leads to the one that plays
func recordReplacement(ctx context.Context, tx *sql.Tx, from, to uuid.UUID) error {
	if err := claimFile(ctx, tx, to); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE replaced_files SET media_file_id = $2 WHERE media_file_id = $1`, from, to); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO replaced_files (old_file_id, media_file_id) VALUES ($1, $2)
		ON CONFLICT (old_file_id) DO UPDATE SET media_file_id = EXCLUDED.media_file_id`, from, to)
	return err
}
