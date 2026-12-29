// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The `matinee.users`, `matinee.media` and `matinee.watch` host APIs for watch-state migration plugins

package plugins

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (i *Instance) installWatchStateAPI(host *goja.Object) {
	if !i.manifest.HasScope("watch-states") {
		return
	}
	db := i.manager.deps.DB

	users := i.vm.NewObject()

	_ = users.Set("list", func() ([]map[string]any, error) {
		rows, err := db.Query(`SELECT id, username FROM users ORDER BY username`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var id, username string
			if err := rows.Scan(&id, &username); err != nil {
				i.manager.logDebug("plugins: skipped a row that failed to scan: %v", err)
				continue
			}
			out = append(out, map[string]any{"id": id, "username": username})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	})

	_ = host.Set("users", users)

	media := i.vm.NewObject()

	// Episode lookups resolve the series by provider id, then the episode by season and number
	_ = media.Set("findByProviderIds", func(def map[string]any) ([]string, error) {
		tmdb, imdb, tvdb := mapNum(def, "tmdb"), mapStr(def, "imdb"), mapNum(def, "tvdb")
		if tmdb <= 0 && imdb == "" && tvdb <= 0 {
			return []string{}, nil
		}
		kind := strings.ToLower(mapStr(def, "type"))
		var rows *sql.Rows
		var err error
		if kind == "episode" {
			season, episode := mapNum(def, "season"), mapNum(def, "episode")
			rows, err = db.Query(`
				SELECT CAST(e.media_file_id AS TEXT) FROM media m
				JOIN tv_series s ON s.media_id = m.id
				JOIN tv_seasons se ON se.series_id = s.id AND se.season_number = $4
				JOIN tv_episodes e ON e.season_id = se.id AND e.episode_number = $5
				WHERE m.media_type IN `+mediatype.SeriesSQL+`
				  AND (($1 > 0 AND m.tmdb_id = $1) OR ($2 <> '' AND m.imdb_id = $2) OR ($3 > 0 AND m.tvdb_id = $3))
				  AND e.media_file_id IS NOT NULL
			`, tmdb, imdb, tvdb, season, episode)
		} else {
			rows, err = db.Query(`
				SELECT CAST(mf.id AS TEXT) FROM media m
				JOIN media_files mf ON mf.media_id = m.id
				WHERE m.media_type IN `+mediatype.FilmSQL+`
				  AND (($1 > 0 AND m.tmdb_id = $1) OR ($2 <> '' AND m.imdb_id = $2) OR ($3 > 0 AND m.tvdb_id = $3))
			`, tmdb, imdb, tvdb)
		}
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				i.manager.logDebug("plugins: skipped a row that failed to scan: %v", err)
				continue
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	})

	_ = host.Set("media", media)

	watch := i.vm.NewObject()

	_ = watch.Set("getStates", func(userID string) ([]map[string]any, error) {
		if _, err := uuid.Parse(strings.TrimSpace(userID)); err != nil {
			return nil, fmt.Errorf("invalid user id")
		}
		rows, err := db.Query(`
			SELECT media_file_id, watched, current_time_seconds, last_played_at
			FROM playback_state WHERE user_id = $1
		`, userID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var fileID string
			var watched bool
			var position float64
			var lastPlayed sql.NullTime
			if err := rows.Scan(&fileID, &watched, &position, &lastPlayed); err != nil {
				i.manager.logDebug("plugins: skipped a row that failed to scan: %v", err)
				continue
			}
			entry := map[string]any{
				"media_file_id":    fileID,
				"watched":          watched,
				"position_seconds": position,
			}
			if lastPlayed.Valid {
				entry["last_played_at"] = lastPlayed.Time.UTC().Format(time.RFC3339)
			}
			out = append(out, entry)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	})

	// Only the fields present in opts change, so migrations copy the source verbatim and stay idempotent
	_ = watch.Set("setState", func(userID, mediaFileID string, opts map[string]any) error {
		uid, err := uuid.Parse(strings.TrimSpace(userID))
		if err != nil {
			return fmt.Errorf("invalid user id")
		}
		if _, err := uuid.Parse(strings.TrimSpace(mediaFileID)); err != nil {
			return fmt.Errorf("invalid media file id")
		}
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, userID).Scan(&exists); err != nil || !exists {
			return fmt.Errorf("user not found")
		}
		var position sql.NullFloat64
		switch v := opts["positionSeconds"].(type) {
		case int64:
			position = sql.NullFloat64{Float64: float64(v), Valid: true}
		case float64:
			position = sql.NullFloat64{Float64: v, Valid: true}
		}
		var watched sql.NullBool
		if v, ok := opts["watched"].(bool); ok {
			watched = sql.NullBool{Bool: v, Valid: true}
		}
		var lastPlayed sql.NullTime
		if v, ok := opts["lastPlayedAt"].(string); ok {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(v)); err == nil {
				lastPlayed = sql.NullTime{Time: t, Valid: true}
			}
		}
		// updated_at is backdated so bulk migrations do not count as active streams
		backdated := "NOW() - INTERVAL '" + models.ActiveStreamsWindow + "'"
		_, err = db.Exec(`
			INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, paused, last_played_at, updated_at)
			VALUES ($1, $2, COALESCE($3, 0), COALESCE($4, FALSE), FALSE, COALESCE($5, NOW()), `+backdated+`)
			ON CONFLICT (user_id, media_file_id) DO UPDATE SET
			    current_time_seconds = COALESCE($3, playback_state.current_time_seconds),
			    watched = COALESCE($4, playback_state.watched),
			    last_played_at = COALESCE($5, playback_state.last_played_at),
			    updated_at = `+backdated+`
		`, userID, mediaFileID, position, watched, lastPlayed)
		if err == nil {
			// Unwatched and never started is the absence of a row, and one left behind shows up under Continue watching
			_, err = db.Exec(`
				DELETE FROM playback_state
				WHERE user_id = $1 AND media_file_id = $2 AND watched = FALSE AND current_time_seconds = 0
			`, userID, mediaFileID)
		}
		if err == nil && i.manager.deps.WatchChanged != nil {
			i.manager.deps.WatchChanged(uid)
		}
		return err
	})

	_ = host.Set("watch", watch)
}

func mapStr(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func mapNum(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}
