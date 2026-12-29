// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Turns the ghost tracks of every playlist back into real entries once a music scan adds their files

package api

import (
	"context"
	"log"
	"strings"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

type ghostTrack struct {
	id, playlistID, source, externalID string
	title, artist, album, isrc         string
	position, duration                 int
	viewer                             string
}

// Hits move into playlist_tracks at the ghost's position, and unmatched ghosts wait for the next scan
func (s *Server) rematchGhostTracks(ctx context.Context, libraryID uuid.UUID) {
	var libraryType string
	if err := s.db.QueryRowContext(ctx, `SELECT library_type FROM libraries WHERE id = $1`, libraryID).Scan(&libraryType); err != nil || libraryType != "music" {
		return
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT g.id, g.playlist_id, g.source, g.external_id, g.title, g.artist, g.album, COALESCE(g.isrc, ''),
		       g.position, COALESCE(g.duration_seconds, 0), p.owner_id, u.is_admin
		FROM playlist_ghost_tracks g
		JOIN playlists p ON p.id = g.playlist_id
		JOIN users u ON u.id = p.owner_id
		ORDER BY g.playlist_id, g.position
	`)
	if err != nil {
		s.logDebug("ghost tracks of library %s not read: %v", libraryID, err)
		return
	}
	var ghosts []ghostTrack
	for rows.Next() {
		var g ghostTrack
		var isAdmin bool
		if err := rows.Scan(&g.id, &g.playlistID, &g.source, &g.externalID, &g.title, &g.artist, &g.album, &g.isrc,
			&g.position, &g.duration, &g.viewer, &isAdmin); err != nil {
			s.logDebug("ghost track skipped, row not read: %v", err)
			continue
		}
		if isAdmin {
			g.viewer = ""
		}
		ghosts = append(ghosts, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		s.logDebug("ghost tracks of library %s not read: %v", libraryID, err)
		return
	}
	matched := 0
	for _, g := range ghosts {
		if ctx.Err() != nil {
			return
		}
		fileID, err := metadata.MatchTrack(ctx, s.db, metadata.TrackQuery{
			Title:           g.title,
			Artists:         strings.Split(g.artist, ", "),
			Album:           g.album,
			DurationSeconds: g.duration,
			ISRC:            g.isrc,
			Viewer:          g.viewer,
		})
		if err != nil {
			s.logDebug("ghost track %s not matched: %v", g.id, err)
			continue
		}
		if fileID == "" {
			continue
		}
		if err := s.resolveGhostTrack(ctx, g, fileID); err != nil {
			s.logDebug("ghost track %s not resolved: %v", g.id, err)
			continue
		}
		matched++
	}
	if matched > 0 {
		log.Printf("Playlists: %d unavailable tracks matched files after the scan of library %s", matched, libraryID)
	}
}

func (s *Server) resolveGhostTrack(ctx context.Context, g ghostTrack, fileID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO playlist_tracks (playlist_id, media_file_id, position, source, external_id)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''))
		ON CONFLICT (playlist_id, media_file_id) DO UPDATE SET
		    position = EXCLUDED.position, source = EXCLUDED.source, external_id = EXCLUDED.external_id
	`, g.playlistID, fileID, g.position, g.source, g.externalID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playlist_ghost_tracks WHERE id = $1`, g.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE playlists SET updated_at = NOW() WHERE id = $1`, g.playlistID); err != nil {
		return err
	}
	return tx.Commit()
}
