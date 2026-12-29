// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-library titles, files, bytes and seek preview coverage, stored after each job and on every set published or removed

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// MissingFiles counts files unreachable at the last scan, which Files and the bytes still include
type libraryStats struct {
	ID                uuid.UUID
	Name              string
	Type              string
	MediaCounts       map[string]int
	Episodes          int
	Files             int
	MissingFiles      int
	MediaBytes        int64
	TrickplayEligible int
	TrickplayReady    int
	TrickplayBytes    int64
}

// Titles are counted by media type, since what an item is differs per library type, and episodes apart
func (s *Server) refreshLibraryStats(ctx context.Context, libraryID *uuid.UUID) error {
	var args []any
	if libraryID != nil {
		args = []any{*libraryID}
	}
	scope := func(keyword, column string) string {
		if libraryID == nil {
			return ""
		}
		return " " + keyword + " " + column + " = $1"
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM libraries`+scope("WHERE", "id"), args...)
	if err != nil {
		return err
	}
	var stats []*libraryStats
	index := map[uuid.UUID]*libraryStats{}
	err = scanRows(rows, func(rows *sql.Rows) error {
		u := &libraryStats{MediaCounts: map[string]int{}}
		if err := rows.Scan(&u.ID); err != nil {
			return err
		}
		index[u.ID] = u
		stats = append(stats, u)
		return nil
	})
	if err != nil {
		return err
	}
	scanInto := func(query string, scan func(u *libraryStats, rows *sql.Rows) error) error {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		return scanRows(rows, func(rows *sql.Rows) error {
			u := &libraryStats{MediaCounts: map[string]int{}}
			if err := scan(u, rows); err != nil {
				return err
			}
			if target := index[u.ID]; target != nil {
				mergeLibraryStats(target, u)
			}
			return nil
		})
	}

	err = scanInto(`SELECT m.library_id, m.media_type, COUNT(*) FROM media m`+scope("WHERE", "m.library_id")+`
		GROUP BY m.library_id, m.media_type`, func(u *libraryStats, rows *sql.Rows) error {
		var mediaType string
		var count int
		if err := rows.Scan(&u.ID, &mediaType, &count); err != nil {
			return err
		}
		u.MediaCounts[mediaType] = count
		return nil
	})
	if err != nil {
		return err
	}
	err = scanInto(`
		SELECT m.library_id, COUNT(mf.id), COALESCE(SUM(mf.file_size), 0),
		       COALESCE(SUM(CASE WHEN mf.missing_since IS NOT NULL THEN 1 ELSE 0 END), 0)
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id`+scope("WHERE", "m.library_id")+`
		GROUP BY m.library_id`, func(u *libraryStats, rows *sql.Rows) error {
		return rows.Scan(&u.ID, &u.Files, &u.MediaBytes, &u.MissingFiles)
	})
	if err != nil {
		return err
	}
	err = scanInto(`
		SELECT m.library_id, COUNT(*)
		FROM tv_episodes te
		JOIN tv_seasons ts ON ts.id = te.season_id
		JOIN tv_series se ON se.id = ts.series_id
		JOIN media m ON m.id = se.media_id`+scope("WHERE", "m.library_id")+`
		GROUP BY m.library_id`, func(u *libraryStats, rows *sql.Rows) error {
		return rows.Scan(&u.ID, &u.Episodes)
	})
	if err != nil {
		return err
	}
	err = scanInto(`
		SELECT m.library_id, COUNT(*), COUNT(ts.media_file_id), COALESCE(SUM(ts.bytes), 0)
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		LEFT JOIN trickplay_sets ts ON ts.media_file_id = mf.id
		WHERE m.media_type IN `+mediatype.VisualSQL+` AND COALESCE(mf.video_codec, '') <> ''`+scope("AND", "m.library_id")+`
		GROUP BY m.library_id`, func(u *libraryStats, rows *sql.Rows) error {
		return rows.Scan(&u.ID, &u.TrickplayEligible, &u.TrickplayReady, &u.TrickplayBytes)
	})
	if err != nil {
		return err
	}

	for _, u := range stats {
		counts, err := json.Marshal(u.MediaCounts)
		if err != nil {
			return err
		}
		// Libraries deleted mid-count fail the foreign key, which is the right outcome
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO library_stats (library_id, media_counts, episodes, files, missing_files, media_bytes,
			                           trickplay_eligible, trickplay_ready, trickplay_bytes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (library_id) DO UPDATE SET
			    media_counts = excluded.media_counts, episodes = excluded.episodes, files = excluded.files,
			    missing_files = excluded.missing_files, media_bytes = excluded.media_bytes,
			    trickplay_eligible = excluded.trickplay_eligible, trickplay_ready = excluded.trickplay_ready,
			    trickplay_bytes = excluded.trickplay_bytes`,
			u.ID, string(counts), u.Episodes, u.Files, u.MissingFiles, u.MediaBytes,
			u.TrickplayEligible, u.TrickplayReady, u.TrickplayBytes); err != nil {
			s.logDebug("library stats for %s not stored: %v", u.ID, err)
		}
	}
	return nil
}

func mergeLibraryStats(into, from *libraryStats) {
	maps.Copy(into.MediaCounts, from.MediaCounts)
	into.Episodes += from.Episodes
	into.Files += from.Files
	into.MissingFiles += from.MissingFiles
	into.MediaBytes += from.MediaBytes
	into.TrickplayEligible += from.TrickplayEligible
	into.TrickplayReady += from.TrickplayReady
	into.TrickplayBytes += from.TrickplayBytes
}

// Runs after every library job, whatever its outcome, since a cancelled scan can still have changed rows
func (s *Server) libraryChanged(libraryID uuid.UUID) {
	if err := s.refreshLibraryStats(s.bgCtx(), &libraryID); err != nil {
		s.logDebug("library stats for %s not refreshed: %v", libraryID, err)
	}
	s.rematchGhostTracks(s.bgCtx(), libraryID)
	s.queueTrackLyrics(libraryID)
}

// Libraries without a stored row are counted first
func (s *Server) storedLibraryStats(ctx context.Context, libraryID *uuid.UUID) ([]libraryStats, error) {
	read := func() ([]libraryStats, bool, error) {
		query := `
			SELECT l.id, l.name, l.library_type, ls.library_id IS NOT NULL, COALESCE(ls.media_counts, '{}'),
			       COALESCE(ls.episodes, 0), COALESCE(ls.files, 0), COALESCE(ls.missing_files, 0), COALESCE(ls.media_bytes, 0),
			       COALESCE(ls.trickplay_eligible, 0), COALESCE(ls.trickplay_ready, 0), COALESCE(ls.trickplay_bytes, 0)
			FROM libraries l
			LEFT JOIN library_stats ls ON ls.library_id = l.id`
		var args []any
		if libraryID != nil {
			query += ` WHERE l.id = $1`
			args = append(args, *libraryID)
		}
		rows, err := s.db.QueryContext(ctx, query+` ORDER BY l.name`, args...)
		if err != nil {
			return nil, false, err
		}
		var stats []libraryStats
		complete := true
		err = scanRows(rows, func(rows *sql.Rows) error {
			var u libraryStats
			var stored bool
			var counts string
			if err := rows.Scan(&u.ID, &u.Name, &u.Type, &stored, &counts, &u.Episodes, &u.Files, &u.MissingFiles,
				&u.MediaBytes, &u.TrickplayEligible, &u.TrickplayReady, &u.TrickplayBytes); err != nil {
				return err
			}
			complete = complete && stored
			u.MediaCounts = map[string]int{}
			_ = json.Unmarshal([]byte(counts), &u.MediaCounts)
			stats = append(stats, u)
			return nil
		})
		return stats, complete, err
	}
	stats, complete, err := read()
	if err != nil || complete {
		return stats, err
	}
	if err := s.refreshLibraryStats(ctx, libraryID); err != nil {
		return nil, err
	}
	stats, _, err = read()
	return stats, err
}

func scanRows(rows *sql.Rows, scan func(*sql.Rows) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Server) getLibraryStats(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	library, err := s.loadLibrary(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}
	stats, err := s.storedLibraryStats(c.Request.Context(), &id)
	if err != nil || len(stats) != 1 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read library statistics"})
		return
	}

	u := stats[0]
	trickplay := gin.H{"enabled": false, "eligible": 0, "ready": 0, "bytes": int64(0)}
	if libraryTrickplayEnabled(library.LibraryType, library.AdvancedSettings) {
		trickplay = gin.H{"enabled": true, "eligible": u.TrickplayEligible, "ready": u.TrickplayReady, "bytes": u.TrickplayBytes}
	}
	c.JSON(http.StatusOK, gin.H{
		"media_counts":  u.MediaCounts,
		"episodes":      u.Episodes,
		"files":         u.Files,
		"missing_files": u.MissingFiles,
		"media_bytes":   u.MediaBytes,
		"trickplay":     trickplay,
	})
}
