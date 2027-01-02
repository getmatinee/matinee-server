// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Losing a row, an id or a membership is worse than failing, so the copy runs both ways and is compared against what went in

package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type roundTripSeed struct {
	user, library, media, file, series, season, episode uuid.UUID
	playlist, list                                      uuid.UUID
	session                                             uuid.UUID
	device                                              string
	expires                                             time.Time
}

// One row in every shape the migration carries, so a forgotten table shows up as a missing row and not a silent zero
func seedRoundTrip(t *testing.T, db *sql.DB) roundTripSeed {
	t.Helper()
	s := roundTripSeed{
		user: uuid.New(), library: uuid.New(), media: uuid.New(), file: uuid.New(),
		series: uuid.New(), season: uuid.New(), episode: uuid.New(),
		playlist: uuid.New(), list: uuid.New(),
		session: uuid.New(), device: "web:" + uuid.NewString(),
		expires: time.Date(2030, time.January, 2, 3, 4, 5, 0, time.UTC),
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, 'roundtrip', 'rt@example.test', 'x')`, s.user)
	exec(`INSERT INTO auth_sessions (id, user_id, device_id, expires_at) VALUES ($1, $2, $3, $4)`, s.session, s.user, s.device, s.expires)
	exec(`INSERT INTO refresh_tokens (user_id, token_hash, chain, expires_at) VALUES ($1, 'roundtrip-refresh', $2, $3)`, s.user, s.session, s.expires)
	exec(`INSERT INTO refresh_rotations (previous_hash, replacement_hash, chain, valid_until)
		VALUES ('roundtrip-previous', 'roundtrip-refresh', $1, $2)`, s.session, s.expires.Add(-time.Hour))
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'Round trip', 'tv')`, s.library)
	exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, s.library, s.user)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Round Trip Show', 'tv_series')`, s.media, s.library)
	exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds, file_size, mtime)
		VALUES ($1, $2, 'tv/Round Trip/S01E01.mkv', 1800, 123456, 99)`, s.file, s.media)
	exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, s.series, s.media)
	exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 1)`, s.season, s.series)
	exec(`INSERT INTO tv_episodes (id, season_id, episode_number, media_file_id) VALUES ($1, $2, 1, $3)`, s.episode, s.season, s.file)
	exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at)
		VALUES ($1, $2, 615.5, TRUE, NOW())`, s.user, s.file)
	exec(`INSERT INTO play_events (user_id, media_file_id, media_id, media_type, started_at, max_position_seconds, completed)
		VALUES ($1, $2, $3, 'tv_series', NOW(), 615.5, TRUE)`, s.user, s.file, s.media)
	exec(`INSERT INTO playlists (id, owner_id, name) VALUES ($1, $2, 'Round trip playlist')`, s.playlist, s.user)
	exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id) VALUES ($1, $2)`, s.playlist, s.file)
	exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'Round trip list')`, s.list, s.user)
	exec(`INSERT INTO user_list_items (list_id, media_id) VALUES ($1, $2)`, s.list, s.media)
	exec(`INSERT INTO media_file_fingerprints (media_file_id, file_size, mtime_ns, fingerprint)
		VALUES ($1, 123456, 99000000000, 'v1:roundtrip')`, s.file)
	exec(`INSERT INTO app_settings (key, value) VALUES ('server', '{"default_language":"de"}')`)
	return s
}

func assertRoundTrip(t *testing.T, db *sql.DB, s roundTripSeed, where string) {
	t.Helper()
	var version int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil || version != baselineSchemaVersion+len(schemaSteps) {
		t.Errorf("%s: schema version = %d, want the latest, err=%v", where, version, err)
	}
	var title string
	if err := db.QueryRow(`SELECT title FROM media WHERE id = $1`, s.media).Scan(&title); err != nil || title != "Round Trip Show" {
		t.Errorf("%s: the item did not survive with its id, title=%q err=%v", where, title, err)
	}
	var position float64
	var watched bool
	if err := db.QueryRow(`SELECT current_time_seconds, watched FROM playback_state WHERE media_file_id = $1`, s.file).
		Scan(&position, &watched); err != nil || position != 615.5 || !watched {
		t.Errorf("%s: watch history changed, position=%v watched=%v err=%v", where, position, watched, err)
	}
	var episodeFile uuid.UUID
	if err := db.QueryRow(`SELECT media_file_id FROM tv_episodes WHERE id = $1`, s.episode).Scan(&episodeFile); err != nil || episodeFile != s.file {
		t.Errorf("%s: the episode lost its file, got %v err=%v", where, episodeFile, err)
	}
	for _, m := range []struct {
		name  string
		query string
		arg   uuid.UUID
	}{
		{"playlist membership", `SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1`, s.playlist},
		{"list membership", `SELECT COUNT(*) FROM user_list_items WHERE list_id = $1`, s.list},
		{"fingerprint", `SELECT COUNT(*) FROM media_file_fingerprints WHERE media_file_id = $1`, s.file},
		{"play event", `SELECT COUNT(*) FROM play_events WHERE media_file_id = $1`, s.file},
		{"library grant", `SELECT COUNT(*) FROM library_permissions WHERE library_id = $1`, s.library},
	} {
		var count int
		if err := db.QueryRow(m.query, m.arg).Scan(&count); err != nil || count != 1 {
			t.Errorf("%s: %s did not survive, count=%d err=%v", where, m.name, count, err)
		}
	}
	var setting string
	if err := db.QueryRow(`SELECT value FROM app_settings WHERE key = 'server'`).Scan(&setting); err != nil ||
		!strings.Contains(setting, "de") {
		t.Errorf("%s: settings did not survive, value=%q err=%v", where, setting, err)
	}
	var sessionUser, refreshUser uuid.UUID
	var device, previousHash, replacementHash string
	var sessionExpiry, refreshExpiry, rotationExpiry time.Time
	err := db.QueryRow(`SELECT a.user_id, a.device_id, a.expires_at, r.user_id, r.expires_at,
		g.previous_hash, g.replacement_hash, g.valid_until
		FROM auth_sessions a JOIN refresh_tokens r ON r.chain = a.id
		JOIN refresh_rotations g ON g.chain = a.id AND g.replacement_hash = r.token_hash
		WHERE a.id = $1`, s.session).Scan(&sessionUser, &device, &sessionExpiry, &refreshUser, &refreshExpiry,
		&previousHash, &replacementHash, &rotationExpiry)
	if err != nil {
		t.Fatalf("%s: the session and refresh chain did not survive: %v", where, err)
	}
	if sessionUser != s.user || refreshUser != s.user || device != s.device ||
		!sessionExpiry.Equal(s.expires) || !refreshExpiry.Equal(s.expires) || !rotationExpiry.Equal(s.expires.Add(-time.Hour)) ||
		previousHash != "roundtrip-previous" || replacementHash != "roundtrip-refresh" {
		t.Errorf("%s: the session owner, device, expiry or refresh rotation changed", where)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM auth_sessions WHERE id = $1`, s.session); err != nil {
		t.Fatalf("%s: session revocation failed: %v", where, err)
	}
	for _, table := range []string{"refresh_tokens", "refresh_rotations"} {
		var remaining int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE chain = $1`, s.session).Scan(&remaining); err != nil || remaining != 0 {
			t.Errorf("%s: revocation left %d rows in %s, err=%v", where, remaining, table, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}

// Needs the scratch PostgreSQL, because the tool refuses to copy between two databases of one backend
func TestMigrateCarriesEverythingBothWays(t *testing.T) {
	dsn := os.Getenv("MATINEE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MATINEE_TEST_DATABASE_URL to a scratch PostgreSQL to cover migrate-db")
	}
	postgresURL := scratchPostgresURL(t, dsn)

	dir := t.TempDir()
	sourceURL := "sqlite://" + filepath.Join(dir, "source.db")
	source, err := NewConnection(sourceURL)
	if err != nil {
		t.Fatalf("open the source: %v", err)
	}
	if err := RunMigrations(source); err != nil {
		t.Fatalf("source schema: %v", err)
	}
	seed := seedRoundTrip(t, source)
	source.Close()

	quiet := func(string, ...any) {}
	if err := Migrate(sourceURL, postgresURL, quiet); err != nil {
		t.Fatalf("migrate to PostgreSQL: %v", err)
	}
	forward, err := NewConnection(postgresURL)
	if err != nil {
		t.Fatalf("reopen PostgreSQL: %v", err)
	}
	assertRoundTrip(t, forward, seed, "after the copy to PostgreSQL")
	forward.Close()

	backURL := "sqlite://" + filepath.Join(dir, "back.db")
	if err := Migrate(postgresURL, backURL, quiet); err != nil {
		t.Fatalf("migrate back to SQLite: %v", err)
	}
	back, err := NewConnection(backURL)
	if err != nil {
		t.Fatalf("reopen SQLite: %v", err)
	}
	defer back.Close()
	assertRoundTrip(t, back, seed, "after the copy back to SQLite")
}

func TestACopyThatStopsNamesTheTableRow(t *testing.T) {
	dir := t.TempDir()
	open := func(name, schema string) *sql.DB {
		db, err := NewConnection("sqlite://" + filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		return db
	}
	source := open("source.db", `CREATE TABLE item (id TEXT, size INTEGER); INSERT INTO item VALUES ('first', 1), ('broken-one', -1), ('last', 2)`)
	target := open("target.db", `CREATE TABLE item (id TEXT, size INTEGER CHECK (size > 0))`)
	tx, err := source.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = copyTable(tx, target, "item", nil); err == nil || !strings.Contains(err.Error(), "row 2") || !strings.Contains(err.Error(), "broken-one") {
		t.Errorf("error = %v, want the row it stopped at", err)
	}
}
