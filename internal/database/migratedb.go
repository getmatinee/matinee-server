// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Copies a Matinee database between the two backends, in either direction

package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
)

// Foreign-key order of the base schema, and a test asserts the list matches the schema
var migratedTables = []string{
	"users",
	"libraries",
	"library_paths",
	"library_jobs",
	"media",
	"book_series_meta",
	"media_files",
	"media_extras",
	"media_file_probes",
	"media_file_fingerprints",
	"intro_analysis_failures",
	"media_kind_overrides",
	"tv_series",
	"tv_seasons",
	"tv_episodes",
	"tv_episode_parts",
	"replaced_files",
	"episode_metadata_attempts",
	"genres",
	"media_genres",
	"keywords",
	"media_keywords",
	"app_settings",
	"media_audio_tracks",
	"media_subtitle_tracks",
	"playback_state",
	"playback_stops",
	"continue_hidden",
	"subtitle_offsets",
	"play_events",
	"series_track_prefs",
	"library_language_prefs",
	"registration_secrets",
	"registration_sessions",
	"library_permissions",
	"kids_library_permissions",
	"user_lists",
	"user_list_items",
	"user_list_shares",
	"playlists",
	"playlist_tracks",
	"playlist_shares",
	"playlist_ghost_tracks",
	"favorite_tracks",
	"media_segments",
	"device_tokens",
	"auth_sessions",
	"refresh_tokens",
	"refresh_rotations",
	"password_resets",
	"sign_in_events",
	"email_outbox",
	"device_kids_mode",
	"devices",
	"bandwidth_samples",
	"plugin_registries",
	"plugins",
	"plugin_storage",
	"people",
	"media_cast",
	"person_details",
	"artists",
	"trickplay_sets",
	"library_stats",
}

const migrateBatchRows = 1000

// The target must be a new SQLite file or an empty PostgreSQL database, and the source opens first since the last NewConnection sets the process dialect
func Migrate(fromURL, toURL string, logf func(string, ...any)) error {
	fromBackend, _, err := ParseURL(fromURL)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	toBackend, toTarget, err := ParseURL(toURL)
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if fromBackend == toBackend {
		return fmt.Errorf("migrate-db copies between backends, but source and target are both %s", fromBackend)
	}
	if toBackend == BackendSQLite {
		if _, err := os.Stat(toTarget); err == nil {
			return fmt.Errorf("the target %s already exists. Move it away first", toTarget)
		}
	}

	source, err := NewConnection(fromURL)
	if err != nil {
		return fmt.Errorf("failed to open the source database: %w", err)
	}
	defer source.Close()
	if err := RunMigrations(source); err != nil {
		return fmt.Errorf("failed to bring the source schema up to date: %w", err)
	}

	target, err := NewConnection(toURL)
	if err != nil {
		return fmt.Errorf("failed to open the target database: %w", err)
	}
	defer Close(target)
	if err := RunMigrations(target); err != nil {
		return fmt.Errorf("failed to build the target schema: %w", err)
	}
	if toBackend == BackendPostgres {
		if err := requireEmptyTarget(target); err != nil {
			return err
		}
	}

	// One read transaction over the whole copy, so every table comes from the same snapshot
	snapshot, err := source.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  fromBackend == BackendPostgres,
	})
	if err != nil {
		return fmt.Errorf("failed to open the source snapshot: %w", err)
	}
	defer func() { _ = snapshot.Rollback() }()

	for _, table := range migratedTables {
		coerce, err := targetCoercions(target, toBackend, table)
		if err != nil {
			return fmt.Errorf("failed to read the column types of %s: %w", table, err)
		}
		copied, err := copyTable(snapshot, target, table, coerce)
		if err != nil {
			return fmt.Errorf("failed to copy %s: %w", table, err)
		}
		var sourceCount int
		if err := snapshot.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&sourceCount); err != nil {
			return fmt.Errorf("failed to count %s on the source: %w", table, err)
		}
		if copied != sourceCount {
			return fmt.Errorf("%s copied %d of %d rows", table, copied, sourceCount)
		}
		logf("Copied %s (%d rows)", table, copied)
	}

	if toBackend == BackendSQLite {
		// Failing to run the check says nothing about the copy, so that error travels
		fkProblems, err := countForeignKeyProblems(target)
		if err != nil {
			return err
		}
		if fkProblems > 0 {
			return fmt.Errorf("the copied database fails its foreign-key check with %d problems", fkProblems)
		}
	}
	return nil
}

func countForeignKeyProblems(target *sql.DB) (int, error) {
	rows, err := target.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return 0, fmt.Errorf("failed to run the foreign-key check: %w", err)
	}
	defer rows.Close()
	problems := 0
	for rows.Next() {
		problems++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to run the foreign-key check: %w", err)
	}
	return problems, nil
}

// Fresh PostgreSQL targets may carry the schema, but any data means the copy would interleave two installs
func requireEmptyTarget(target *sql.DB) error {
	for _, table := range migratedTables {
		var count int
		if err := target.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			return fmt.Errorf("failed to inspect the target table %s: %w", table, err)
		}
		if count > 0 {
			return fmt.Errorf("the target database is not empty, %s has %d rows", table, count)
		}
	}
	return nil
}

// SQLite hands booleans over as 0/1 integers, which PostgreSQL refuses for boolean columns
func targetCoercions(target *sql.DB, backend Backend, table string) (map[string]bool, error) {
	if backend != BackendPostgres {
		return nil, nil
	}
	rows, err := target.Query(`SELECT column_name FROM information_schema.columns
		WHERE table_name = $1 AND data_type = 'boolean'`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	boolCols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		boolCols[name] = true
	}
	return boolCols, rows.Err()
}

func copyTable(source *sql.Tx, target *sql.DB, table string, boolCols map[string]bool) (int, error) {
	rows, err := source.Query(`SELECT * FROM ` + table)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return 0, err
	}

	placeholders := make([]string, len(columns))
	for i := range columns {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		table, strings.Join(columns, ", "), strings.Join(placeholders, ", "))

	copied := 0
	tx, err := target.Begin()
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		values := make([]any, len(columns))
		scans := make([]any, len(columns))
		for i := range values {
			scans[i] = &values[i]
		}
		if err := rows.Scan(scans...); err != nil {
			_ = tx.Rollback()
			return copied, fmt.Errorf("row %d: %w", copied+1, err)
		}
		// PostgreSQL byte slices hold text because the catalog has no binary columns
		for i, v := range values {
			switch tv := v.(type) {
			case []byte:
				values[i] = string(tv)
			case int64:
				if boolCols[columns[i]] {
					values[i] = tv != 0
				}
			}
		}
		if _, err := tx.Exec(insert, values...); err != nil {
			_ = tx.Rollback()
			return copied, fmt.Errorf("row %d with %s %v: %w", copied+1, columns[0], values[0], err)
		}
		copied++
		if copied%migrateBatchRows == 0 {
			if err := tx.Commit(); err != nil {
				return copied, err
			}
			if tx, err = target.Begin(); err != nil {
				return copied, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = tx.Rollback()
		return copied, err
	}
	return copied, tx.Commit()
}
