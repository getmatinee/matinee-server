// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Shared scanner helpers for path resolution, filename parsing, media-row carry-over and SQL null adapters

package scanner

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// os.ReadDir reports a linked directory as a plain symlink, so the link is followed
func entryIsDir(dir string, entry fs.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	return entry.Type()&fs.ModeSymlink != 0 && isDir(filepath.Join(dir, entry.Name()))
}

// Name order, following linked directories. Unreadable entries are skipped with a warning and only cancellation stops the walk
func walkIndexableFiles(ctx context.Context, libraryType, root string, logf jobLogger, visit func(path string, info os.FileInfo)) error {
	cache, _ := ctx.Value(scanDiscoveryKey{}).(*scanDiscovery)
	key := libraryType + "|" + filepath.Clean(root)
	if cache != nil {
		if files, ok := cache.walks[key]; ok {
			for _, file := range files {
				if err := ctx.Err(); err != nil {
					return err
				}
				visit(file.path, file.info)
			}
			return nil
		}
	}
	var files []discoveredFile
	var walkErr error
	partial := false
	visited := map[string]struct{}{}
	var walk func(dir string)
	walk = func(dir string) {
		if walkErr != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			walkErr = err
			return
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			logf.Warnf("Skipping %s: %v", dir, err)
			partial = true
			return
		}
		if _, seen := visited[resolved]; seen {
			return
		}
		visited[resolved] = struct{}{}
		entries, err := scanReadDir(ctx, dir)
		if err != nil {
			if ctx.Err() != nil {
				walkErr = ctx.Err()
				return
			}
			logf.Warnf("Skipping %s: %v", dir, err)
			partial = true
			return
		}
		single := singleTitleFolder(libraryType, dir, entries)
		for _, entry := range entries {
			name := entry.Name()
			path := filepath.Join(dir, name)
			if entryIsDir(dir, entry) {
				if !skipsTitleDir(name, single) {
					walk(path)
				}
				continue
			}
			if !mediatype.ShouldIndex(libraryType, path) {
				continue
			}
			info, err := entry.Info()
			if entry.Type()&fs.ModeSymlink != 0 {
				info, err = os.Stat(path)
			}
			if err != nil {
				logf.Warnf("Skipping %s: %v", path, err)
				partial = true
				continue
			}
			if info.IsDir() {
				continue
			}
			files = append(files, discoveredFile{path: path, info: info})
			visit(path, info)
		}
	}
	walk(root)
	// Lists missing whatever could not be read are no inventory a later pass may trust
	if cache != nil && walkErr == nil && !partial && ctx.Err() == nil {
		cache.walks[key] = files
	}
	if walkErr != nil {
		return walkErr
	}
	return ctx.Err()
}

// Scans, replacement searches and their preview share the name from disk
func SourceTitle(library *models.Library, path, kind string) string {
	if mediatype.IsSeries(kind) {
		return metadata.StripProviderTags(filepath.Base(path))
	}
	if parser, ok := pluginNameParser(library); ok {
		if parsed, matched := parser.ParseMovie(path); matched && strings.TrimSpace(parsed.Title) != "" {
			if parsed.Year != nil {
				return fmt.Sprintf("%s (%d)", parsed.Title, *parsed.Year)
			}
			return parsed.Title
		}
	}
	name := metadata.StripProviderTags(filepath.Base(path))
	parent := metadata.StripProviderTags(filepath.Base(filepath.Dir(path)))
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	switch strings.ToLower(stem) {
	case "movie", "film", "video", "index", "title":
		if parent != "." && parent != "" && parent != "/" {
			return parent
		}
	}
	title := guessTitleFromFilename(name)
	if metadata.ExtractYearFromTitle(title) == nil {
		folder, year := metadata.ParseReleaseName(parent)
		if year != nil && strings.EqualFold(folder, title) {
			return fmt.Sprintf("%s (%d)", title, *year)
		}
	}
	return title
}

func guessTitleFromFilename(name string) string {
	ext := filepath.Ext(name)
	raw := norm.NFC.String(strings.TrimSuffix(name, ext))

	clean, year := metadata.ParseReleaseName(raw)
	if clean != "" {
		if year != nil {
			return fmt.Sprintf("%s (%d)", clean, *year)
		}
		return clean
	}

	title := strings.ReplaceAll(raw, ".", " ")
	title = strings.ReplaceAll(title, "_", " ")
	title = strings.TrimSpace(title)
	if title == "" {
		return "Untitled"
	}
	return title
}

// Moves history only for the selected file and rejects an outdated ownership snapshot
func moveMediaFile(tx *sql.Tx, fileID, from, to uuid.UUID) error {
	result, err := tx.Exec(`UPDATE media_files SET media_id = $2 WHERE id = $1 AND media_id = $3`, fileID, to, from)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("media file %s changed ownership during the scan", fileID)
	}
	_, err = tx.Exec(`UPDATE play_events SET media_id = $2, media_type = (SELECT media_type FROM media WHERE id = $2) WHERE media_file_id = $1`, fileID, to)
	return err
}

// Leaves whatever the destination already holds for a viewer untouched, and reports the rows it moved
func carryFileHistory(ctx context.Context, tx *sql.Tx, from, to uuid.UUID) (int64, error) {
	events, err := tx.ExecContext(ctx, `
		UPDATE play_events
		SET media_file_id = $2,
		    media_id = (SELECT media_id FROM media_files WHERE id = $2),
		    media_type = (SELECT m.media_type FROM media m JOIN media_files mf ON mf.media_id = m.id WHERE mf.id = $2)
		WHERE media_file_id = $1
	`, from, to)
	if err != nil {
		return 0, err
	}
	movedEvents, err := events.RowsAffected()
	if err != nil {
		return 0, err
	}
	states, err := tx.ExecContext(ctx, `
		UPDATE playback_state
		SET media_file_id = $2, updated_at = NOW()
		WHERE media_file_id = $1
		  AND NOT EXISTS (SELECT 1 FROM playback_state kept WHERE kept.media_file_id = $2 AND kept.user_id = playback_state.user_id)
	`, from, to)
	if err != nil {
		return 0, err
	}
	movedStates, err := states.RowsAffected()
	if err != nil {
		return 0, err
	}
	return movedEvents + movedStates, nil
}

func copyMediaMemberships(db sqlExecer, from []uuid.UUID, to uuid.UUID) error {
	if len(from) == 0 {
		return nil
	}
	_, err := db.Exec(`
		INSERT INTO user_list_items (list_id, media_id, position, added_at)
		SELECT list_id, $1, position, added_at FROM user_list_items WHERE media_id IN `+database.In(2, len(from))+`
		ON CONFLICT DO NOTHING
	`, database.Expand([]any{to}, from)...)
	return err
}

func mapLibraryMediaType(libraryType string) string {
	switch libraryType {
	case "tv":
		return "tv_series"
	case "documentary":
		return "documentary"
	case "music":
		return "music"
	case "audiobooks":
		return "audiobook"
	default:
		return "movie"
	}
}

func parseIntSafe(value string) int {
	if value == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
		return n
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func nullableInt(value int) sql.NullInt32 {
	if value <= 0 {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(value), Valid: true}
}

func yearFromBasename(path string) *int {
	return metadata.ExtractYearFromTitle(filepath.Base(path))
}

func pluginNameParser(library *models.Library) (plugins.NameParser, bool) {
	scanner := strings.ToLower(strings.TrimSpace(library.Scanner))
	if scanner == "" || scanner == "matinee-default" {
		return nil, false
	}
	return plugins.ScannerByID(scanner)
}
