// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Music playlist CRUD, track management, and sharing endpoints

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type playlistResponse struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	CoverURL    *string   `json:"cover_url"`
	IsPublic    bool      `json:"is_public"`
	Owner       bool      `json:"owner"`
	TrackCount  int       `json:"track_count"`
	Contains    bool      `json:"contains"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CoverURLs   []string  `json:"cover_urls,omitempty"`
	Synced      bool      `json:"synced,omitempty"`
}

// Separates the aggregated cover URLs with a control byte no URL can carry
const coverSeparator = "\x1f"

func coverCandidates(source, position, added, access string) string {
	return fmt.Sprintf(`(
		SELECT %[5]s FROM (
			SELECT d.poster, d.pos, d.added FROM (
				SELECT m.poster_url AS poster, %[2]s AS pos, %[3]s AS added,
				       row_number() OVER (PARTITION BY m.poster_url ORDER BY %[2]s, %[3]s) AS rn
				FROM %[1]s
				  AND m.poster_url IS NOT NULL AND m.poster_url <> ''
				  AND %[4]s
			) d
			WHERE d.rn = 1
			ORDER BY d.pos, d.added
			LIMIT 4
		) c
	)`, source, position, added, access,
		database.SQLDialect().GroupConcat("c.poster", coverSeparator, "c.pos, c.added"))
}

// The scan counterpart of coverCandidates
func splitCoverList(s sql.NullString) []string {
	if !s.Valid || s.String == "" {
		return nil
	}
	return strings.Split(s.String, coverSeparator)
}

// Reports whether the user owns the playlist and whether it exists
func (s *Server) playlistOwner(userID, playlistID uuid.UUID) (bool, bool, error) {
	owner, _, exists, err := s.collectionOwner(playlistShareScope, userID, playlistID)
	return owner, exists, err
}

func (s *Server) listPlaylists(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var fileID uuid.UUID
	hasFile := false
	if v := strings.TrimSpace(c.Query("media_file_id")); v != "" {
		if parsed, err := uuid.Parse(v); err == nil {
			fileID = parsed
			hasFile = true
		}
	}
	window := pageQuery(c, maxListLimit)
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM playlists p WHERE `+playlistShareScope.accessSQL("p", 1, false), userID).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlists"})
		return
	}
	access := accessPredicate(c, collectionMediaCols, 1)
	covers := coverCandidates(`playlist_tracks cpt
			JOIN media_files cmf ON cmf.id = cpt.media_file_id
			JOIN media m ON cmf.media_id = m.id
			WHERE cpt.playlist_id = p.id`, "cpt.position", "cpt.added_at", access)
	// Ghost tracks belong to no library, so they count for every viewer while real tracks pass the access predicate
	rows, err := s.db.Query(`
		SELECT p.id, p.name, p.description, p.cover_url, p.is_public, (p.owner_id = $1) AS owner,
		       (SELECT COUNT(*) FROM playlist_tracks pt
		        JOIN media_files mf ON mf.id = pt.media_file_id
		        JOIN media m ON mf.media_id = m.id
		        WHERE pt.playlist_id = p.id AND `+access+`)
		       + (SELECT COUNT(*) FROM playlist_ghost_tracks pg WHERE pg.playlist_id = p.id),
		       ($2 AND EXISTS (SELECT 1 FROM playlist_tracks c
		                       WHERE c.playlist_id = p.id AND c.media_file_id = $3)) AS contains,
		       p.created_at, p.updated_at, `+covers+`
		FROM playlists p
		WHERE `+playlistShareScope.accessSQL("p", 1, false)+`
		ORDER BY owner DESC, p.updated_at DESC, p.id
		LIMIT $4 OFFSET $5
	`, userID, hasFile, fileID, window.limit, window.offset())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlists"})
		return
	}
	defer rows.Close()
	playlists := []playlistResponse{}
	for rows.Next() {
		var p playlistResponse
		var desc, cover, coverURLs sql.NullString
		if err := rows.Scan(&p.ID, &p.Name, &desc, &cover, &p.IsPublic, &p.Owner, &p.TrackCount, &p.Contains, &p.CreatedAt, &p.UpdatedAt, &coverURLs); err != nil {
			s.logDebug("playlists: skipped a row that failed to scan: %v", err)
			continue
		}
		p.CoverURLs = splitCoverList(coverURLs)
		if desc.Valid {
			p.Description = &desc.String
		}
		if cover.Valid {
			p.CoverURL = &cover.String
		}
		playlists = append(playlists, p)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlists"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"playlists": playlists, "total": total, "page": window.page, "limit": window.limit})
}

// Bare array of media_file_ids across the user's own playlists, so clients light up "in a playlist" with one request
func (s *Server) listPlaylistTrackIDs(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT pt.media_file_id
		FROM playlist_tracks pt
		JOIN playlists p ON p.id = pt.playlist_id
		WHERE p.owner_id = $1
	`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlist tracks"})
		return
	}
	ids, err := s.scanIDList(rows, "playlists")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlist tracks"})
		return
	}
	c.JSON(http.StatusOK, ids)
}

func (s *Server) createPlaylist(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		IsPublic    bool   `json:"is_public"`
	}
	if !bindJSON(c, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Name required"})
		return
	}
	id := uuid.New()
	if _, err := s.db.Exec(`
		INSERT INTO playlists (id, owner_id, name, description, is_public) VALUES ($1, $2, $3, $4, $5)
	`, id, userID, name, database.NullIfBlank(body.Description), body.IsPublic); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create playlist"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id, "name": name})
}

func (s *Server) getPlaylist(c *gin.Context) {
	userID, id, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	// Clients delete their offline copy on 404, so only a missing or hidden playlist may answer it
	allowed, err := s.userCanViewCollection(playlistShareScope, userID, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlist"})
		return
	}
	if !allowed {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	var p playlistResponse
	var desc, cover sql.NullString
	err = s.db.QueryRow(`
		SELECT id, name, description, cover_url, is_public, (owner_id = $2) AS owner, created_at, updated_at
		FROM playlists WHERE id = $1
	`, id, userID).Scan(&p.ID, &p.Name, &desc, &cover, &p.IsPublic, &p.Owner, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlist"})
		return
	}
	if desc.Valid {
		p.Description = &desc.String
	}
	if cover.Valid {
		p.CoverURL = &cover.String
	}
	if p.Synced, err = playlistSynced(c.Request.Context(), s.db, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load playlist"})
		return
	}

	trackQuery := `
		SELECT ` + musicTrackColumns + `
		FROM playlist_tracks pt
		JOIN media_files mf ON mf.id = pt.media_file_id
		JOIN media m ON mf.media_id = m.id
		WHERE pt.playlist_id = $1
	`
	trackArgs := []any{id}
	trackQuery, trackArgs = s.appendContentFilters(c, trackQuery, trackArgs, collectionMediaCols)
	trackQuery += ` ORDER BY pt.position, pt.added_at`

	rows, err := s.db.Query(trackQuery, trackArgs...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}
	defer rows.Close()
	tracks, err := s.scanMusicTrackRows(rows)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}
	positions := map[string]int{}
	posRows, err := s.db.Query(`SELECT media_file_id, position FROM playlist_tracks WHERE playlist_id = $1`, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}
	for posRows.Next() {
		var fileID string
		var position int
		if posRows.Scan(&fileID, &position) == nil {
			positions[fileID] = position
		}
	}
	err = posRows.Err()
	posRows.Close()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}
	for i := range tracks {
		if position, ok := positions[tracks[i].MediaFileID]; ok {
			tracks[i].Position = &position
		}
	}

	// Entries without a local file, created by sync plugins, show as unavailable rows
	type ghostTrackResponse struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Artist   string `json:"artist,omitempty"`
		Album    string `json:"album,omitempty"`
		Source   string `json:"source,omitempty"`
		Position int    `json:"position"`
	}
	ghosts := []ghostTrackResponse{}
	ghostRows, err := s.db.Query(`
		SELECT id, title, artist, album, source, position
		FROM playlist_ghost_tracks WHERE playlist_id = $1
		ORDER BY position, added_at
	`, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}
	for ghostRows.Next() {
		var g ghostTrackResponse
		if ghostRows.Scan(&g.ID, &g.Title, &g.Artist, &g.Album, &g.Source, &g.Position) == nil {
			ghosts = append(ghosts, g)
		}
	}
	err = ghostRows.Err()
	ghostRows.Close()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load tracks"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"playlist": p, "tracks": tracks, "ghost_tracks": ghosts})
}

func (s *Server) removePlaylistGhostTrack(c *gin.Context) {
	userID, playlistID, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	ghostID, err := uuid.Parse(c.Param("ghostId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid track id"})
		return
	}
	owner, exists, err := s.playlistOwner(userID, playlistID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove track"})
		return
	}
	if !exists || !owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	if err := s.removeGhostTrack(playlistID, ghostID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove track"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}

func (s *Server) removeGhostTrack(playlistID, ghostID uuid.UUID) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`DELETE FROM playlist_ghost_tracks WHERE id = $1 AND playlist_id = $2`, ghostID, playlistID)
	if err != nil {
		return err
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if removed > 0 {
		if _, err := tx.Exec(`UPDATE playlists SET updated_at = NOW() WHERE id = $1`, playlistID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) updatePlaylist(c *gin.Context) {
	userID, id, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	owner, exists, err := s.playlistOwner(userID, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update playlist"})
		return
	}
	if !exists || !owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	// Absent fields stay as stored, an empty cover_url returns to the mosaic, and any other cover must be a visible track's poster
	var body struct {
		Name        string  `json:"name"`
		Description string  `json:"description"`
		IsPublic    *bool   `json:"is_public"`
		CoverURL    *string `json:"cover_url"`
	}
	if !bindJSON(c, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Name required"})
		return
	}
	isPublic := body.IsPublic != nil && *body.IsPublic
	cover := ""
	if body.CoverURL != nil {
		cover = strings.TrimSpace(*body.CoverURL)
	}
	if cover != "" {
		var valid bool
		if err := s.db.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM playlist_tracks pt
				JOIN media_files mf ON mf.id = pt.media_file_id
				JOIN media m ON mf.media_id = m.id
				WHERE pt.playlist_id = $2 AND m.poster_url = $3 AND `+accessPredicate(c, collectionMediaCols, 1)+`
			)`, userID, id, cover).Scan(&valid); err != nil || !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cover_url must be the poster of a track in this playlist"})
			return
		}
	}
	if _, err := s.db.Exec(`
		UPDATE playlists SET name = $2, description = $3,
		       is_public = CASE WHEN $4 THEN $5 ELSE is_public END,
		       cover_url = CASE WHEN $6 THEN NULLIF($7, '') ELSE cover_url END,
		       updated_at = NOW()
		WHERE id = $1
	`, id, name, database.NullIfBlank(body.Description), body.IsPublic != nil, isPublic, body.CoverURL != nil, cover); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update playlist"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Playlist updated"})
}

func (s *Server) deletePlaylist(c *gin.Context) {
	userID, id, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	res, err := s.db.Exec(`DELETE FROM playlists WHERE id = $1 AND owner_id = $2`, id, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete playlist"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Playlist deleted"})
}

func (s *Server) addPlaylistTrack(c *gin.Context) {
	userID, id, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	owner, exists, err := s.playlistOwner(userID, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not add track"})
		return
	}
	if !exists || !owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	var body struct {
		MediaFileID string `json:"media_file_id"`
	}
	if !bindJSON(c, &body) {
		return
	}
	fileID, err := s.parseCurrentFile(c, body.MediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}
	if !s.requestCanAccessMediaFile(c, fileID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Track not found"})
		return
	}
	if _, err := s.db.Exec(`
		INSERT INTO playlist_tracks (playlist_id, media_file_id, position)
		VALUES ($1, $2, `+database.PlaylistAppendPositionSQL(1)+`)
		ON CONFLICT (playlist_id, media_file_id) DO NOTHING
	`, id, fileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not add track"})
		return
	}
	_, _ = s.db.Exec(`UPDATE playlists SET updated_at = NOW() WHERE id = $1`, id)
	c.JSON(http.StatusOK, gin.H{"message": "added"})
}

func (s *Server) removePlaylistTrack(c *gin.Context) {
	userID, id, ok := s.userAndPathID(c, "playlist")
	if !ok {
		return
	}
	trackID, err := uuid.Parse(c.Param("trackId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid track id"})
		return
	}
	owner, exists, err := s.playlistOwner(userID, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove track"})
		return
	}
	if !exists || !owner {
		c.JSON(http.StatusNotFound, gin.H{"error": "Playlist not found"})
		return
	}
	if _, err := s.db.Exec(`DELETE FROM playlist_tracks WHERE playlist_id = $1 AND media_file_id = $2`, id, trackID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove track"})
		return
	}
	_, _ = s.db.Exec(`UPDATE playlists SET updated_at = NOW() WHERE id = $1`, id)
	c.JSON(http.StatusOK, gin.H{"message": "removed"})
}
