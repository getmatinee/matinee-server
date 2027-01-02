// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The matinee.playlists and matinee.music host APIs for playlist-sync plugins

package plugins

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/metadata"
)

func (i *Instance) installPlaylistAPI(host *goja.Object) {
	if !i.manifest.HasScope("playlists") {
		return
	}
	db := i.manager.deps.DB

	playlists := i.vm.NewObject()

	_ = playlists.Set("list", func() ([]map[string]any, error) {
		rows, err := db.Query(`
			SELECT p.id, p.name, u.username,
			       (SELECT COUNT(*) FROM playlist_tracks pt WHERE pt.playlist_id = p.id)
			FROM playlists p JOIN users u ON u.id = p.owner_id
			ORDER BY p.name
		`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var id, name, owner string
			var count int
			if err := rows.Scan(&id, &name, &owner, &count); err != nil {
				i.manager.logDebug("plugins: skipped a row that failed to scan: %v", err)
				continue
			}
			out = append(out, map[string]any{"id": id, "name": name, "owner_username": owner, "track_count": count})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	})

	_ = playlists.Set("get", func(playlistID string) (map[string]any, error) {
		var name string
		if err := db.QueryRow(`SELECT name FROM playlists WHERE id = $1`, playlistID).Scan(&name); err != nil {
			return nil, fmt.Errorf("playlist not found")
		}
		tracks, err := i.playlistTracks(playlistID)
		if err != nil {
			return nil, err
		}
		ghosts, err := i.playlistGhosts(playlistID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": playlistID, "name": name, "tracks": tracks, "ghost_tracks": ghosts}, nil
	})

	// Creating a name the user already has returns the existing playlist's id, so syncs are idempotent
	_ = playlists.Set("create", func(ownerUsername, name string) (string, error) {
		name = strings.TrimSpace(name)
		if name == "" {
			return "", fmt.Errorf("playlist name required")
		}
		var ownerID string
		if err := db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1)`, strings.TrimSpace(ownerUsername)).Scan(&ownerID); err != nil {
			return "", fmt.Errorf("user %q not found", ownerUsername)
		}
		var existing string
		if err := db.QueryRow(`SELECT id FROM playlists WHERE owner_id = $1 AND name = $2`, ownerID, name).Scan(&existing); err == nil {
			return existing, nil
		}
		var id string
		err := db.QueryRow(`
			INSERT INTO playlists (owner_id, name) VALUES ($1, $2) RETURNING id
		`, ownerID, name).Scan(&id)
		return id, err
	})

	_ = playlists.Set("addTrack", func(playlistID, mediaFileID string, opts map[string]any) error {
		return addPlaylistTrack(db, playlistID, mediaFileID, opts)
	})

	_ = playlists.Set("reconcileTracks", func(playlistID, source string, seen []string) (int64, error) {
		return reconcilePlaylistTracks(db, playlistID, source, seen)
	})

	_ = playlists.Set("removeTrack", func(playlistID, mediaFileID string) error {
		return removePlaylistTrack(db, playlistID, mediaFileID)
	})

	_ = playlists.Set("addGhostTrack", func(playlistID string, def map[string]any) (string, error) {
		return addPlaylistGhostTrack(db, playlistID, def)
	})

	_ = playlists.Set("removeGhostTrack", func(ghostID string) error {
		return removePlaylistGhostTrack(db, ghostID)
	})

	_ = playlists.Set("clearGhostTracks", func(playlistID, source string) error {
		return clearPlaylistGhostTracks(db, playlistID, source)
	})

	_ = host.Set("playlists", playlists)

	music := i.vm.NewObject()

	_ = music.Set("searchTracks", func(query any) ([]map[string]any, error) {
		switch q := query.(type) {
		case string:
			return searchMusicTracks(db, q, "", "")
		case map[string]any:
			return searchMusicTracks(db, mapStr(q, "title"), mapStr(q, "artist"), mapStr(q, "username"))
		}
		return []map[string]any{}, nil
	})

	// The one local file an external track names, or null. The rules live in metadata.MatchTrack
	_ = music.Set("matchTrack", func(def map[string]any) (map[string]any, error) {
		viewer, err := viewerScope(db, mapStr(def, "username"))
		if err != nil {
			return nil, err
		}
		var artists []string
		if list, ok := def["artists"].([]any); ok {
			for _, a := range list {
				if name := strings.TrimSpace(fmt.Sprint(a)); name != "" {
					artists = append(artists, name)
				}
			}
		}
		fileID, err := metadata.MatchTrack(i.manager.ctx, db, metadata.TrackQuery{
			Title:           mapStr(def, "title"),
			Artists:         artists,
			Album:           mapStr(def, "album"),
			DurationSeconds: int(mapNum(def, "duration_ms") / 1000),
			ISRC:            mapStr(def, "isrc"),
			Viewer:          viewer,
		})
		if err != nil || fileID == "" {
			return nil, err
		}
		return map[string]any{"media_file_id": fileID}, nil
	})

	_ = host.Set("music", music)
}

func (i *Instance) playlistTracks(playlistID string) ([]map[string]any, error) {
	rows, err := i.manager.deps.DB.Query(`
		SELECT pt.media_file_id, COALESCE(NULLIF(mf.title, ''), mf.file_path), m.title
		FROM playlist_tracks pt
		JOIN media_files mf ON mf.id = pt.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE pt.playlist_id = $1 ORDER BY pt.position, pt.added_at
	`, playlistID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tracks := []map[string]any{}
	for rows.Next() {
		var fileID, title, album string
		if err := rows.Scan(&fileID, &title, &album); err != nil {
			return nil, err
		}
		tracks = append(tracks, map[string]any{"media_file_id": fileID, "title": title, "album": album})
	}
	return tracks, rows.Err()
}

// Plugins act on what is missing here, so a list that broke off must never pass for a complete one
func (i *Instance) playlistGhosts(playlistID string) ([]map[string]any, error) {
	rows, err := i.manager.deps.DB.Query(`
		SELECT id, title, artist, album, source, external_id, COALESCE(duration_seconds, 0), COALESCE(isrc, '')
		FROM playlist_ghost_tracks WHERE playlist_id = $1 ORDER BY position, added_at
	`, playlistID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ghosts := []map[string]any{}
	for rows.Next() {
		var id, title, artist, album, source, externalID, isrc string
		var seconds int
		if err := rows.Scan(&id, &title, &artist, &album, &source, &externalID, &seconds, &isrc); err != nil {
			return nil, err
		}
		ghosts = append(ghosts, map[string]any{
			"id": id, "title": title, "artist": artist, "album": album,
			"source": source, "external_id": externalID, "duration_ms": seconds * 1000, "isrc": isrc,
		})
	}
	return ghosts, rows.Err()
}

// Returns "" when the search may see every library, which covers an admin and a caller that did not scope
func viewerScope(db *sql.DB, username string) (string, error) {
	if strings.TrimSpace(username) == "" {
		return "", nil
	}
	var id string
	var isAdmin bool
	if err := db.QueryRow(`SELECT id, is_admin FROM users WHERE LOWER(username) = LOWER($1)`, strings.TrimSpace(username)).Scan(&id, &isAdmin); err != nil {
		return "", fmt.Errorf("user %q not found", username)
	}
	if isAdmin {
		return "", nil
	}
	return id, nil
}

func searchMusicTracks(db *sql.DB, title, artist, username string) ([]map[string]any, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return []map[string]any{}, nil
	}
	viewer, err := viewerScope(db, username)
	if err != nil {
		return nil, err
	}
	predicate, args := database.TrackSearchPredicate("mf", 1, title)
	fold := database.SQLDialect().Fold
	query := `
		SELECT mf.id, COALESCE(NULLIF(mf.title, ''), mf.file_path), m.title, COALESCE(NULLIF(mf.artist, ''), m.album_artist, ''),
		       COALESCE(CAST(m.library_id AS TEXT), '')
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE m.media_type = 'music' AND mf.missing_since IS NULL AND ` + predicate
	if viewer != "" {
		args = append(args, viewer)
		query += " AND " + database.LibraryGrantSQL("m.library_id", len(args))
	}
	args = append(args, strings.ToLower(title))
	query += ` ORDER BY (` + fold("mf.title") + fmt.Sprintf(` = $%d) DESC`, len(args))
	if artist = strings.TrimSpace(artist); artist != "" {
		args = append(args, "%"+strings.ToLower(artist)+"%")
		query += `, (` + fold("COALESCE(NULLIF(mf.artist, ''), m.album_artist, '')") + fmt.Sprintf(` LIKE $%d) DESC`, len(args))
	}
	query += `, mf.title LIMIT 25`

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var fileID, trackTitle, album, trackArtist, libraryID string
		if rows.Scan(&fileID, &trackTitle, &album, &trackArtist, &libraryID) == nil {
			out = append(out, map[string]any{
				"media_file_id": fileID, "title": trackTitle, "album": album,
				"artist": trackArtist, "library_id": libraryID,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type playlistChange struct {
	tx      *sql.Tx
	changed int64
}

func (c *playlistChange) exec(query string, args ...any) error {
	res, err := c.tx.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	c.changed += n
	return err
}

// Commits the writes together with the playlist's updated_at, which moves only when they changed a row, since clients refetch a playlist whose stamp moved
func changePlaylistTracks(db *sql.DB, playlistID string, writes func(c *playlistChange) error) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	change := &playlistChange{tx: tx}
	if err := writes(change); err != nil {
		return 0, err
	}
	if change.changed > 0 {
		if _, err := tx.Exec(`UPDATE playlists SET updated_at = NOW() WHERE id = $1`, playlistID); err != nil {
			return 0, err
		}
	}
	return change.changed, tx.Commit()
}

func addPlaylistTrack(db *sql.DB, playlistID, mediaFileID string, opts map[string]any) error {
	source, externalID := mapStr(opts, "source"), mapStr(opts, "external_id")
	_, hasPosition := opts["position"]

	positionSQL := database.PlaylistAppendPositionSQL(1)
	args := []any{playlistID, mediaFileID}
	if hasPosition {
		args = append(args, mapNum(opts, "position"))
		positionSQL = `$3`
	}

	_, err := changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		if source == "" || externalID == "" {
			return c.exec(`
				INSERT INTO playlist_tracks (playlist_id, media_file_id, position)
				VALUES ($1, $2, `+positionSQL+`)
				ON CONFLICT (playlist_id, media_file_id) DO NOTHING
			`, args...)
		}
		if err := c.exec(`
			DELETE FROM playlist_tracks
			WHERE playlist_id = $1 AND source = $2 AND external_id = $3 AND media_file_id <> $4
		`, playlistID, source, externalID, mediaFileID); err != nil {
			return err
		}
		if err := c.exec(`
			DELETE FROM playlist_ghost_tracks WHERE playlist_id = $1 AND source = $2 AND external_id = $3
		`, playlistID, source, externalID); err != nil {
			return err
		}
		srcArg, extArg := len(args)+1, len(args)+2
		// The WHERE keeps a re-sync of an unchanged row from counting as a change
		return c.exec(fmt.Sprintf(`
			INSERT INTO playlist_tracks (playlist_id, media_file_id, position, source, external_id)
			VALUES ($1, $2, `+positionSQL+`, $%d, $%d)
			ON CONFLICT (playlist_id, media_file_id) DO UPDATE SET
			    position = EXCLUDED.position, source = EXCLUDED.source, external_id = EXCLUDED.external_id
			WHERE playlist_tracks.position IS DISTINCT FROM EXCLUDED.position
			   OR playlist_tracks.source IS DISTINCT FROM EXCLUDED.source
			   OR playlist_tracks.external_id IS DISTINCT FROM EXCLUDED.external_id
		`, srcArg, extArg), append(args, source, externalID)...)
	})
	return err
}

func removePlaylistTrack(db *sql.DB, playlistID, mediaFileID string) error {
	_, err := changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		return c.exec(`DELETE FROM playlist_tracks WHERE playlist_id = $1 AND media_file_id = $2`, playlistID, mediaFileID)
	})
	return err
}

func reconcilePlaylistTracks(db *sql.DB, playlistID, source string, seen []string) (int64, error) {
	if strings.TrimSpace(source) == "" {
		return 0, fmt.Errorf("source required")
	}
	query := `
		DELETE FROM playlist_tracks
		WHERE playlist_id = $1 AND source = $2 AND external_id IS NOT NULL`
	args := []any{playlistID, source}
	if len(seen) > 0 {
		query += ` AND external_id NOT IN ` + database.In(3, len(seen))
		args = database.Expand(args, seen)
	}
	return changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		return c.exec(query, args...)
	})
}

func addPlaylistGhostTrack(db *sql.DB, playlistID string, def map[string]any) (string, error) {
	title := mapStr(def, "title")
	if title == "" {
		return "", fmt.Errorf("ghost track title required")
	}
	var duration any
	if ms := mapNum(def, "duration_ms"); ms > 0 {
		duration = int(ms / 1000)
	}
	source, externalID := mapStr(def, "source"), mapStr(def, "external_id")
	var id string
	_, err := changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		// Repeating the stored ghost updates nothing and returns no row, so its id comes from a read
		err := c.tx.QueryRow(`
			INSERT INTO playlist_ghost_tracks (playlist_id, title, artist, album, source, external_id, position, duration_seconds, isrc)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''))
			ON CONFLICT (playlist_id, source, external_id) WHERE source != '' AND external_id != ''
			DO UPDATE SET title = EXCLUDED.title, artist = EXCLUDED.artist, album = EXCLUDED.album, position = EXCLUDED.position,
			              duration_seconds = EXCLUDED.duration_seconds, isrc = EXCLUDED.isrc
			WHERE playlist_ghost_tracks.title IS DISTINCT FROM EXCLUDED.title
			   OR playlist_ghost_tracks.artist IS DISTINCT FROM EXCLUDED.artist
			   OR playlist_ghost_tracks.album IS DISTINCT FROM EXCLUDED.album
			   OR playlist_ghost_tracks.position IS DISTINCT FROM EXCLUDED.position
			   OR playlist_ghost_tracks.duration_seconds IS DISTINCT FROM EXCLUDED.duration_seconds
			   OR playlist_ghost_tracks.isrc IS DISTINCT FROM EXCLUDED.isrc
			RETURNING id
		`, playlistID, title, mapStr(def, "artist"), mapStr(def, "album"), source, externalID,
			int(mapNum(def, "position")), duration, strings.ToUpper(mapStr(def, "isrc"))).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return c.tx.QueryRow(`
				SELECT id FROM playlist_ghost_tracks WHERE playlist_id = $1 AND source = $2 AND external_id = $3
			`, playlistID, source, externalID).Scan(&id)
		}
		if err != nil {
			return err
		}
		c.changed++
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func removePlaylistGhostTrack(db *sql.DB, ghostID string) error {
	var playlistID string
	err := db.QueryRow(`SELECT playlist_id FROM playlist_ghost_tracks WHERE id = $1`, ghostID).Scan(&playlistID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		return c.exec(`DELETE FROM playlist_ghost_tracks WHERE id = $1`, ghostID)
	})
	return err
}

func clearPlaylistGhostTracks(db *sql.DB, playlistID, source string) error {
	_, err := changePlaylistTracks(db, playlistID, func(c *playlistChange) error {
		return c.exec(`DELETE FROM playlist_ghost_tracks WHERE playlist_id = $1 AND source = $2`, playlistID, source)
	})
	return err
}
