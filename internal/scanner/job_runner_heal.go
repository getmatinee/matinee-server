// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Idempotent self-heal passes for music and audiobook libraries that converge rows on what a fresh scan writes

package scanner

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (r *Scanner) healAudioLibrary(ctx context.Context, library *models.Library, logf jobLogger) {
	if mediatype.IsAudiobook(mapLibraryMediaType(library.LibraryType)) {
		r.healBookSeriesSplits(ctx, library, logf)
		r.healContradictedAudiobookMatches(ctx, library, logf)
	} else {
		r.healCollectionFolderMatches(ctx, library, logf)
	}
	r.regradeAlbumMetadataStatus(library, logf)
	r.reportDuplicateAlbumIDs(library, logf)
}

func (r *Scanner) regradeAlbumMetadataStatus(library *models.Library, logf jobLogger) {
	result, err := r.deps.DB.Exec(`
		UPDATE media SET metadata_status = 'partial'
		WHERE library_id = $1 AND media_type IN `+mediatype.AudioSQL+`
		  AND metadata_status = 'matched' AND metadata_locked = FALSE
		  AND NOT `+MetadataMatchedSQL+`
	`, library.ID)
	if err != nil {
		return
	}
	if n, _ := result.RowsAffected(); n > 0 {
		logf.Infof("Re-graded %d albums with incomplete metadata for retry", n)
	}
}

func (r *Scanner) healPlaceholderAuthors(library *models.Library, logf jobLogger) {
	rows, err := r.deps.DB.Query(`
		SELECT DISTINCT album_artist FROM media
		WHERE library_id = $1 AND media_type = 'audiobook'
		  AND album_artist IS NOT NULL AND album_artist != ''
	`, library.ID)
	if err != nil {
		return
	}
	defer rows.Close()
	var placeholders []string
	for rows.Next() {
		var artist string
		if err := rows.Scan(&artist); err != nil {
			r.deps.LogDebug("heal: skipped a row that failed to scan: %v", err)
			continue
		}
		if metadata.IsPlaceholderAuthor(artist) {
			placeholders = append(placeholders, artist)
		}
	}
	if rows.Err() != nil || len(placeholders) == 0 {
		return
	}
	result, err := r.deps.DB.Exec(`
		UPDATE media SET album_artist = NULL, updated_at = NOW()
		WHERE library_id = $1 AND media_type = 'audiobook'
		  AND metadata_locked = FALSE AND album_artist IN `+database.In(2, len(placeholders))+`
	`, database.Expand([]any{library.ID}, placeholders)...)
	if err != nil {
		return
	}
	if n, _ := result.RowsAffected(); n > 0 {
		logf.Infof("Cleared placeholder author names on %d audiobooks", n)
	}
}

func (r *Scanner) reportDuplicateAlbumIDs(library *models.Library, logf jobLogger) {
	duplicates := 0
	for _, catalog := range []struct{ column, label string }{{"audible_asin", "ASIN"}, {"musicbrainz_id", "MusicBrainz release"}} {
		duplicates += r.countDuplicateCatalogIDs(library, catalog.column, catalog.label, logf)
	}
	if duplicates == 0 {
		return
	}
	r.deps.AlertCoded("warn",
		"Library "+library.Name+" has "+strconv.Itoa(duplicates)+" catalog IDs shared by several albums. See the job log",
		"alerts.duplicateAlbumMatches",
		map[string]string{"library": library.Name, "count": strconv.Itoa(duplicates)})
}

func (r *Scanner) countDuplicateCatalogIDs(library *models.Library, column, label string, logf jobLogger) int {
	groups, err := r.sharedCatalogGroups(library, column)
	if err != nil {
		return 0
	}
	for id, members := range groups {
		var message strings.Builder
		fmt.Fprintf(&message, "Duplicate catalog match: %s %s is on %d albums", label, id, len(members))
		for _, album := range members {
			fmt.Fprintf(&message, "\n  %s, %d tracks, %s, /media/detail?id=%s",
				album.title, album.tracks, path.Dir(album.path), album.id)
		}
		logf.Infof("%s", message.String())
	}
	return len(groups)
}

type sharedCatalogAlbum struct {
	id     uuid.UUID
	title  string
	artist string
	path   string
	tracks int
	locked bool
}

// The column name comes from the catalog table and never from a request
func (r *Scanner) sharedCatalogGroups(library *models.Library, column string) (map[string][]sharedCatalogAlbum, error) {
	rows, err := r.deps.DB.Query(`
		SELECT m.`+column+`, m.id, m.title, COALESCE(m.album_artist, ''), m.metadata_locked,
		       (SELECT COUNT(*) FROM media_files mf WHERE mf.media_id = m.id),
		       COALESCE((SELECT mf.file_path FROM media_files mf
		                 WHERE mf.media_id = m.id ORDER BY mf.file_path LIMIT 1), '')
		FROM media m
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.AudioSQL+`
		  AND COALESCE(m.`+column+`, '') <> ''
		  AND m.`+column+` IN (
		      SELECT `+column+` FROM media
		      WHERE library_id = $1 AND media_type IN `+mediatype.AudioSQL+`
		        AND COALESCE(`+column+`, '') <> ''
		      GROUP BY `+column+` HAVING COUNT(*) > 1)
		ORDER BY m.`+column+`, m.created_at, m.id
	`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[string][]sharedCatalogAlbum{}
	for rows.Next() {
		var catalogID string
		var album sharedCatalogAlbum
		if err := rows.Scan(&catalogID, &album.id, &album.title, &album.artist, &album.locked, &album.tracks, &album.path); err != nil {
			r.deps.LogDebug("heal: skipped a row that failed to scan: %v", err)
			continue
		}
		groups[catalogID] = append(groups[catalogID], album)
	}
	return groups, rows.Err()
}

func (r *Scanner) healBookSeriesSplits(ctx context.Context, library *models.Library, logf jobLogger) {
	rows, err := r.deps.DB.Query(`
		SELECT book_series, COUNT(*), MIN(created_at)
		FROM media
		WHERE library_id = $1 AND media_type = 'audiobook'
		  AND book_series IS NOT NULL AND book_series != ''
		GROUP BY book_series
	`, library.ID)
	if err != nil {
		return
	}
	defer rows.Close()
	type spelling struct {
		name  string
		count int
		first time.Time
	}
	groups := map[string][]spelling{}
	for rows.Next() {
		var sp spelling
		if err := rows.Scan(&sp.name, &sp.count, &sp.first); err != nil {
			r.deps.LogDebug("heal: skipped a row that failed to scan: %v", err)
			continue
		}
		if key := metadata.BookSeriesKey(sp.name); key != "" {
			groups[key] = append(groups[key], sp)
		}
	}
	if rows.Err() != nil {
		return
	}
	for _, spellings := range groups {
		if ctx.Err() != nil {
			return
		}
		if len(spellings) < 2 {
			continue
		}
		survivor := spellings[0]
		for _, sp := range spellings[1:] {
			if sp.count > survivor.count || (sp.count == survivor.count && sp.first.Before(survivor.first)) {
				survivor = sp
			}
		}
		tx, err := r.deps.DB.Begin()
		if err != nil {
			return
		}
		merged := true
		for _, sp := range spellings {
			if sp.name == survivor.name {
				continue
			}
			if err := r.deps.MergeBookSeries(tx, library.ID, sp.name, survivor.name); err != nil {
				logf.Warnf("Failed to merge series %s into %s: %v", sp.name, survivor.name, err)
				merged = false
				break
			}
			logf.Infof("Merged series spelling %s into %s", sp.name, survivor.name)
		}
		if !merged {
			_ = tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			continue
		}
		r.deps.RewriteBookSeriesNFOs(library.ID, survivor.name)
	}
}
