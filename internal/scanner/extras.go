// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Trailers and extras beside films and series, found by the names other media servers use and kept in media_extras

package scanner

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

// home is the folder of the title's first file for a film and the show folder for a series. stems are the lower-cased names of a film's files
type extrasOwner struct {
	mediaID uuid.UUID
	series  bool
	home    string
	stems   []string
}

type foundExtra struct {
	path  string
	kind  string
	title string
}

// Folders such as Shorts or Other hold extras only beside the video of a single title, never in a folder of many films
func singleTitleFolder(libraryType, dir string, entries []os.DirEntry) bool {
	if mediatype.IsAudioLibrary(libraryType) {
		return false
	}
	var videos []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !entryIsDir(dir, entry) && mediatype.ShouldIndex(libraryType, path) {
			videos = append(videos, path)
		}
	}
	if len(videos) == 1 {
		return true
	}
	if len(videos) < 2 {
		return false
	}
	parts := groupMovieParts(videos)
	return len(parts) == len(videos) && len(parts.groups()) == 1
}

// The title's own media scan never enters these folders, and the ambiguous names count only beside a single title
func skipsTitleDir(name string, besideSingleTitle bool) bool {
	return mediatype.IsIgnoredDir(name) || mediatype.IsExtrasDir(name) || (besideSingleTitle && mediatype.IsAmbiguousExtrasDir(name))
}

// Empty when the name only repeats the title it belongs to, so a client shows the kind instead
func extraTitle(name, titleName string) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if mediatype.ExtraFileType(name) != "" {
		stem = mediatype.TrimExtraSuffix(name)
	}
	stem = strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(stem)), " ")
	if titleName != "" && strings.EqualFold(stem, strings.Join(strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(titleName)), " ")) {
		return ""
	}
	return stem
}

// Every video below an extras folder, whatever its own name says, since the folder already names the kind
func extrasInFolder(ctx context.Context, dir, kind string) []foundExtra {
	var found []foundExtra
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return fs.SkipDir
		}
		if entry.IsDir() {
			if path != dir && mediatype.IsIgnoredDir(entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !mediatype.IsVideoFile(name) || mediatype.IsSample(name) {
			return nil
		}
		found = append(found, foundExtra{path: path, kind: kind, title: extraTitle(name, "")})
		return nil
	})
	return found
}

func (r *Scanner) loadExtrasOwners(library *models.Library) ([]extrasOwner, error) {
	rows, err := r.deps.DB.Query(`
		SELECT m.id, mf.file_path
		FROM media m
		JOIN media_files mf ON mf.media_id = m.id
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.FilmSQL+` AND mf.missing_since IS NULL
		ORDER BY m.id, `+mediatype.PartOrderBy("mf"), library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owners []extrasOwner
	for rows.Next() {
		var id uuid.UUID
		var rel string
		if err := rows.Scan(&id, &rel); err != nil {
			return nil, err
		}
		abs := mediapath.Resolve(r.deps.Config.MediaPath, rel)
		name := filepath.Base(abs)
		stem := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name))))
		if n := len(owners); n > 0 && owners[n-1].mediaID == id {
			owners[n-1].stems = append(owners[n-1].stems, stem)
			continue
		}
		owners = append(owners, extrasOwner{mediaID: id, home: filepath.Dir(abs), stems: []string{stem}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	series, err := r.deps.DB.Query(`
		SELECT m.id, ts.root_path
		FROM media m
		JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.SeriesSQL+` AND ts.root_path IS NOT NULL AND ts.root_path <> ''
	`, library.ID)
	if err != nil {
		return nil, err
	}
	defer series.Close()
	for series.Next() {
		var id uuid.UUID
		var rel string
		if err := series.Scan(&id, &rel); err != nil {
			return nil, err
		}
		owners = append(owners, extrasOwner{mediaID: id, series: true, home: mediapath.Resolve(r.deps.Config.MediaPath, rel)})
	}
	return owners, series.Err()
}

// Part stems such as "film - part1" also name the film "film", so a loose extra of a stacked film still finds it
func ownsLooseExtra(owner extrasOwner, ownerStem string) bool {
	for _, stem := range owner.stems {
		if stem == ownerStem {
			return true
		}
		if base, _, ok := metadata.SplitPartSuffix(stem); ok && strings.TrimSpace(base) == ownerStem {
			return true
		}
	}
	return false
}

// Films sharing one folder only take loose extras that name them, and extras folders there belong to nobody
func (r *Scanner) discoverFilmExtras(ctx context.Context, libraryType string, owner extrasOwner, shared bool) []foundExtra {
	entries, err := scanReadDir(ctx, owner.home)
	if err != nil {
		return nil
	}
	single := !shared && singleTitleFolder(libraryType, owner.home, entries)
	var found []foundExtra
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(owner.home, name)
		if entryIsDir(owner.home, entry) {
			kind := mediatype.ExtrasDirType(name)
			if shared || kind == "" || (mediatype.IsAmbiguousExtrasDir(name) && !single) {
				continue
			}
			found = append(found, extrasInFolder(ctx, path, kind)...)
			continue
		}
		kind := mediatype.ExtraFileType(name)
		if kind == "" || strings.HasPrefix(name, ".") || !mediatype.IsVideoFile(name) {
			continue
		}
		ownerStem := mediatype.ExtraOwnerStem(name)
		named := ownerStem != "" && ownsLooseExtra(owner, ownerStem)
		if shared && !named {
			continue
		}
		title := ""
		if !named {
			title = extraTitle(name, "")
		}
		found = append(found, foundExtra{path: path, kind: kind, title: title})
	}
	return found
}

// Show-level extras sit in the show folder, and season folders may hold extras folders of their own
func (r *Scanner) discoverSeriesExtras(ctx context.Context, owner extrasOwner) []foundExtra {
	entries, err := scanReadDir(ctx, owner.home)
	if err != nil {
		return nil
	}
	var found []foundExtra
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(owner.home, name)
		if !entryIsDir(owner.home, entry) {
			if kind := mediatype.ExtraFileType(name); kind != "" && !strings.HasPrefix(name, ".") && mediatype.IsVideoFile(name) {
				found = append(found, foundExtra{path: path, kind: kind, title: extraTitle(name, filepath.Base(owner.home))})
			}
			continue
		}
		if mediatype.IsIgnoredDir(name) {
			continue
		}
		if kind := mediatype.ExtrasDirType(name); kind != "" {
			found = append(found, extrasInFolder(ctx, path, kind)...)
			continue
		}
		seasonEntries, err := scanReadDir(ctx, path)
		if err != nil {
			continue
		}
		for _, seasonEntry := range seasonEntries {
			seasonName := seasonEntry.Name()
			seasonPath := filepath.Join(path, seasonName)
			if entryIsDir(path, seasonEntry) {
				if kind := mediatype.ExtrasDirType(seasonName); kind != "" {
					found = append(found, extrasInFolder(ctx, seasonPath, kind)...)
				}
				continue
			}
			if kind := mediatype.ExtraFileType(seasonName); kind != "" && !strings.HasPrefix(seasonName, ".") && mediatype.IsVideoFile(seasonName) {
				found = append(found, foundExtra{path: seasonPath, kind: kind, title: extraTitle(seasonName, filepath.Base(owner.home))})
			}
		}
	}
	return found
}

// Runs after the library's own scan, and a partial scan touches only the titles whose folder changed
func (r *Scanner) scanExtras(ctx context.Context, library *models.Library, logf jobLogger) error {
	if mediatype.IsAudioLibrary(library.LibraryType) {
		return nil
	}
	owners, err := r.loadExtrasOwners(library)
	if err != nil {
		return err
	}
	filmsPerFolder := map[string]int{}
	for _, owner := range owners {
		if !owner.series {
			filmsPerFolder[owner.home]++
		}
	}
	scope := scanScopeOf(ctx)
	kept, removed := 0, 0
	for _, owner := range owners {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !scope.coversRel(r.deps.RelativeFromMediaRoot(owner.home)) {
			continue
		}
		var found []foundExtra
		if owner.series {
			found = r.discoverSeriesExtras(ctx, owner)
		} else {
			found = r.discoverFilmExtras(ctx, library.LibraryType, owner, filmsPerFolder[owner.home] > 1)
		}
		k, d, err := r.syncExtras(ctx, owner.mediaID, found)
		if err != nil {
			logf.Warnf("Could not update the extras of %s: %v", owner.home, err)
			continue
		}
		kept += k
		removed += d
	}
	if kept > 0 || removed > 0 {
		logf.Infof("Extras: %d kept beside their titles, %d removed", kept, removed)
	}
	return nil
}

type storedExtra struct {
	id       uuid.UUID
	size     sql.NullInt64
	mtime    sql.NullInt64
	duration sql.NullInt32
}

// Probes only new and changed files, and a file another title claimed before moves to this one
func (r *Scanner) syncExtras(ctx context.Context, mediaID uuid.UUID, found []foundExtra) (int, int, error) {
	stored := map[string]storedExtra{}
	rows, err := r.deps.DB.QueryContext(ctx, `SELECT id, file_path, file_size, mtime, duration_seconds FROM media_extras WHERE media_id = $1`, mediaID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var row storedExtra
		var rel string
		if err := rows.Scan(&row.id, &rel, &row.size, &row.mtime, &row.duration); err != nil {
			return 0, 0, err
		}
		stored[rel] = row
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}

	seen := map[string]bool{}
	for _, extra := range found {
		info, err := os.Stat(extra.path)
		if err != nil {
			continue
		}
		rel := r.deps.RelativeFromMediaRoot(extra.path)
		if seen[rel] {
			continue
		}
		seen[rel] = true
		row, known := stored[rel]
		if known && row.size.Int64 == info.Size() && row.mtime.Int64 == info.ModTime().Unix() {
			if _, err := r.deps.DB.ExecContext(ctx, `UPDATE media_extras SET extra_type = $2, title = $3 WHERE id = $1 AND (extra_type <> $2 OR title <> $3)`, row.id, extra.kind, extra.title); err != nil {
				return 0, 0, err
			}
			if _, err := os.Stat(r.extraStillPath(row.id)); err != nil {
				r.renderExtraStill(ctx, row.id, extra.path, float64(row.duration.Int32))
			}
			continue
		}
		var duration, width, height sql.NullInt32
		probeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if probed, err := transcode.ProbeInBackground(probeCtx, transcode.FFprobeBin, extra.path); err == nil {
			if probed.Duration > 0 {
				duration = sql.NullInt32{Int32: int32(probed.Duration), Valid: true}
			}
			if video := probed.PrimaryVideo(); video != nil && video.Width > 0 && video.Height > 0 {
				width = sql.NullInt32{Int32: int32(video.Width), Valid: true}
				height = sql.NullInt32{Int32: int32(video.Height), Valid: true}
			}
		}
		cancel()
		var id uuid.UUID
		if err := r.deps.DB.QueryRowContext(ctx, `
			INSERT INTO media_extras (media_id, extra_type, title, file_path, file_size, mtime, duration_seconds, width, height)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (file_path) DO UPDATE SET media_id = EXCLUDED.media_id, extra_type = EXCLUDED.extra_type,
				title = EXCLUDED.title, file_size = EXCLUDED.file_size, mtime = EXCLUDED.mtime,
				duration_seconds = EXCLUDED.duration_seconds, width = EXCLUDED.width, height = EXCLUDED.height
			RETURNING id
		`, mediaID, extra.kind, extra.title, rel, info.Size(), info.ModTime().Unix(), duration, width, height).Scan(&id); err != nil {
			return 0, 0, err
		}
		r.renderExtraStill(ctx, id, extra.path, float64(duration.Int32))
	}

	removed := 0
	for rel, row := range stored {
		if seen[rel] {
			continue
		}
		if _, err := r.deps.DB.ExecContext(ctx, `DELETE FROM media_extras WHERE id = $1`, row.id); err != nil {
			return 0, 0, err
		}
		_ = os.Remove(r.extraStillPath(row.id))
		removed++
	}
	return len(seen), removed, nil
}

func (r *Scanner) extraStillPath(id uuid.UUID) string {
	return transcode.ExtraStillPath(r.deps.Config.MetadataCachePath, id.String())
}

// An extra ffmpeg cannot read gets no still, and the card shows the backdrop of the title
func (r *Scanner) renderExtraStill(ctx context.Context, id uuid.UUID, path string, duration float64) {
	if r.deps.Config.MetadataCachePath == "" {
		return
	}
	renderCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := transcode.RenderExtraStill(renderCtx, transcode.FFmpegBin, path, r.extraStillPath(id), duration); err != nil {
		r.deps.LogDebug("extras: no still for %s: %v", path, err)
	}
}

// Rows the main scan indexed before a folder or a suffix marked them as extras, which cleanup removes like any file that is no media
func isTitleExtraPath(libraryType string, roots []string, abs string, singles map[string]bool) bool {
	if mediatype.IsAudioLibrary(libraryType) {
		return false
	}
	root := ""
	for _, candidate := range roots {
		if mediapath.Within(candidate, abs) && len(candidate) > len(root) {
			root = candidate
		}
	}
	if root == "" {
		return false
	}
	for dir := filepath.Dir(abs); dir != root && len(dir) > len(root); dir = filepath.Dir(dir) {
		if !mediatype.IsAmbiguousExtrasDir(filepath.Base(dir)) {
			continue
		}
		parent := filepath.Dir(dir)
		if parent == root {
			continue
		}
		if strings.EqualFold(libraryType, "tv") {
			return true
		}
		single, known := singles[parent]
		if !known {
			entries, err := os.ReadDir(parent)
			single = err == nil && singleTitleFolder(libraryType, parent, entries)
			singles[parent] = single
		}
		if single {
			return true
		}
	}
	return false
}

func (r *Scanner) libraryRoots(library *models.Library) []string {
	roots := make([]string, 0, len(library.Paths))
	for _, libraryPath := range library.Paths {
		roots = append(roots, filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)))
	}
	slices.Sort(roots)
	return roots
}
