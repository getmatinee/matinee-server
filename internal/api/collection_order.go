// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The owner's manual order of the entries of a list or a playlist

package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// One entry of a collection with the position it is stored at. key names it inside its collection
type orderedEntry struct {
	key      string
	position int
}

var errSyncedPlaylist = errors.New("a synced playlist follows the order of its source")

// Writes every position without gaps and reports whether the order changed
func applyEntryOrder(entries []orderedEntry, named []string, store func(key string, position int) error) (bool, error) {
	order := make([]string, len(entries))
	for i, entry := range entries {
		order[i] = entry.key
	}
	places, moved, err := database.ReorderedPlaces(order, named)
	if err != nil || !moved {
		return false, err
	}
	for _, entry := range entries {
		if place := places[entry.key]; place != entry.position {
			if err := store(entry.key, place); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// Answers the outcome of a reorder, with kind naming the collection in the answer for one the caller does not own
func answerReorder(c *gin.Context, kind string, err error) {
	switch {
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"message": "reordered"})
	case errors.Is(err, sql.ErrNoRows):
		c.JSON(http.StatusNotFound, gin.H{"error": kind + " not found"})
	case errors.Is(err, database.ErrUnknownEntry), errors.Is(err, database.ErrRepeatedEntry):
		c.JSON(http.StatusBadRequest, gin.H{"error": "The order names an entry twice or one the collection does not hold"})
	case errors.Is(err, errSyncedPlaylist):
		c.JSON(http.StatusConflict, gin.H{"error": "A synced playlist follows the order of its source"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the order"})
	}
}

func (s *Server) reorderUserList(c *gin.Context) {
	userID, listID, ok := s.userAndPathID(c, "list")
	if !ok {
		return
	}
	var body struct {
		MediaIDs []string `json:"media_ids"`
	}
	if !bindJSON(c, &body) {
		return
	}
	named, ok := canonicalIDs(body.MediaIDs)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_ids"})
		return
	}
	answerReorder(c, "List", s.reorderList(c.Request.Context(), userID, listID, named))
}

// sql.ErrNoRows stands for a list the user does not own, which answers like one that does not exist
func (s *Server) reorderList(ctx context.Context, userID, listID uuid.UUID, named []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var owns bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_lists WHERE id = $1 AND user_id = $2)`, listID, userID).Scan(&owns); err != nil {
		return err
	}
	if !owns {
		return sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, `SELECT CAST(media_id AS TEXT), position FROM user_list_items WHERE list_id = $1 ORDER BY position, added_at`, listID)
	if err != nil {
		return err
	}
	entries, err := scanOrderedEntries(rows)
	if err != nil {
		return err
	}
	moved, err := applyEntryOrder(entries, named, func(key string, position int) error {
		_, err := tx.ExecContext(ctx, `UPDATE user_list_items SET position = $3 WHERE list_id = $1 AND media_id = $2`, listID, key, position)
		return err
	})
	if err != nil {
		return err
	}
	if moved {
		if _, err := tx.ExecContext(ctx, `UPDATE user_lists SET updated_at = NOW() WHERE id = $1`, listID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type playlistOrderEntry struct {
	TrackID string `json:"track_id"`
	GhostID string `json:"ghost_id"`
}

const (
	trackEntryPrefix = "track:"
	ghostEntryPrefix = "ghost:"
)

func (s *Server) reorderPlaylist(c *gin.Context) {
	userID, playlistID, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	var body struct {
		Entries []playlistOrderEntry `json:"entries"`
	}
	if !bindJSON(c, &body) {
		return
	}
	named := make([]string, 0, len(body.Entries))
	for _, entry := range body.Entries {
		prefix, raw := trackEntryPrefix, entry.TrackID
		if entry.GhostID != "" {
			prefix, raw = ghostEntryPrefix, entry.GhostID
		}
		id, err := uuid.Parse(raw)
		if err != nil || (entry.TrackID != "" && entry.GhostID != "") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid entries"})
			return
		}
		named = append(named, prefix+id.String())
	}
	answerReorder(c, "Playlist", s.reorderPlaylistEntries(c.Request.Context(), userID, playlistID, named))
}

// True while a plugin keeps the playlist in step with a source, which then decides the order
func playlistSynced(ctx context.Context, db rowQueryer, playlistID uuid.UUID) (bool, error) {
	var synced bool
	err := db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM playlist_tracks WHERE playlist_id = $1 AND COALESCE(source, '') <> '')
		    OR EXISTS(SELECT 1 FROM playlist_ghost_tracks WHERE playlist_id = $1 AND source <> '')
	`, playlistID).Scan(&synced)
	return synced, err
}

// Tracks and ghost tracks share one position space, and a track stands before a ghost at the same position, which is how the clients merge the two lists
func (s *Server) reorderPlaylistEntries(ctx context.Context, userID, playlistID uuid.UUID, named []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var owns bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM playlists WHERE id = $1 AND owner_id = $2)`, playlistID, userID).Scan(&owns); err != nil {
		return err
	}
	if !owns {
		return sql.ErrNoRows
	}
	synced, err := playlistSynced(ctx, tx, playlistID)
	if err != nil {
		return err
	}
	if synced {
		return errSyncedPlaylist
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT entry_key, position FROM (
			SELECT '`+trackEntryPrefix+`' || CAST(media_file_id AS TEXT) AS entry_key, position, 0 AS ghost, added_at
			FROM playlist_tracks WHERE playlist_id = $1
			UNION ALL
			SELECT '`+ghostEntryPrefix+`' || CAST(id AS TEXT), position, 1, added_at
			FROM playlist_ghost_tracks WHERE playlist_id = $1
		) entries
		ORDER BY position, ghost, added_at`, playlistID)
	if err != nil {
		return err
	}
	entries, err := scanOrderedEntries(rows)
	if err != nil {
		return err
	}
	moved, err := applyEntryOrder(entries, named, func(key string, position int) error {
		if id, isGhost := strings.CutPrefix(key, ghostEntryPrefix); isGhost {
			_, err := tx.ExecContext(ctx, `UPDATE playlist_ghost_tracks SET position = $3 WHERE playlist_id = $1 AND id = $2`, playlistID, id, position)
			return err
		}
		id, _ := strings.CutPrefix(key, trackEntryPrefix)
		_, err := tx.ExecContext(ctx, `UPDATE playlist_tracks SET position = $3 WHERE playlist_id = $1 AND media_file_id = $2`, playlistID, id, position)
		return err
	})
	if err != nil {
		return err
	}
	if moved {
		if _, err := tx.ExecContext(ctx, `UPDATE playlists SET updated_at = NOW() WHERE id = $1`, playlistID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func scanOrderedEntries(rows *sql.Rows) ([]orderedEntry, error) {
	defer rows.Close()
	var entries []orderedEntry
	for rows.Next() {
		var entry orderedEntry
		if err := rows.Scan(&entry.key, &entry.position); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// The ids in the spelling the database returns, false when one of them is no id
func canonicalIDs(raw []string) ([]string, bool) {
	ids := make([]string, 0, len(raw))
	for _, value := range raw {
		id, err := uuid.Parse(value)
		if err != nil {
			return nil, false
		}
		ids = append(ids, id.String())
	}
	return ids, true
}
