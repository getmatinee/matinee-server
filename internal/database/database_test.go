// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the backend selection, the SQLite query rewriter and the derived SQLite schema

package database

import (
	"database/sql"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresStartupDoesNotWaitForHandshakeIndefinitely(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		db, err := NewConnection("postgres://test:test@" + listener.Addr().String() + "/test?sslmode=disable")
		if db != nil {
			db.Close()
		}
		done <- err
	}()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatalf("stalled handshake returned %v", err)
		}
	case <-time.After(12 * time.Second):
		connection.Close()
		t.Fatalf("database startup exceeded its connection budget: %v", <-done)
	}
}

func TestParseURLSelectsTheBackend(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		backend Backend
		target  string
		wantErr bool
	}{
		{"empty selects the embedded default", "", BackendSQLite, DefaultSQLitePath, false},
		{"postgres URL", "postgres://u:p@h:5432/db", BackendPostgres, "postgres://u:p@h:5432/db", false},
		{"postgresql URL", "postgresql://u:p@h/db", BackendPostgres, "postgresql://u:p@h/db", false},
		{"key-value DSN", "host=localhost dbname=matinee", BackendPostgres, "host=localhost dbname=matinee", false},
		{"sqlite triple slash keeps the absolute path", "sqlite:///data/matinee.db", BackendSQLite, "/data/matinee.db", false},
		{"sqlite triple slash with a Windows drive drops the leading slash", "sqlite:///C:/ProgramData/Matinee/matinee.db", BackendSQLite, "C:/ProgramData/Matinee/matinee.db", false},
		{"sqlite Windows drive with backslashes", `sqlite:///D:\Matinee\matinee.db`, BackendSQLite, `D:\Matinee\matinee.db`, false},
		{"sqlite double slash", "sqlite://tmp/matinee.db", BackendSQLite, "tmp/matinee.db", false},
		{"sqlite single path", "sqlite:/data/matinee.db", BackendSQLite, "/data/matinee.db", false},
		{"bare absolute path", "/var/lib/matinee/matinee.db", BackendSQLite, "/var/lib/matinee/matinee.db", false},
		{"unknown scheme errors", "mysql://nope", "", "", true},
		{"sqlite without a path errors", "sqlite://", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, target, err := ParseURL(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = %v %v, want error", tc.raw, backend, target)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q): %v", tc.raw, err)
			}
			if backend != tc.backend || target != tc.target {
				t.Fatalf("ParseURL(%q) = %v %q, want %v %q", tc.raw, backend, target, tc.backend, tc.target)
			}
		})
	}
}

func TestRedactDSNStripsPasswords(t *testing.T) {
	cases := map[string]string{
		"postgres://matinee:s3cret@db:5432/matinee?sslmode=disable": "postgres://matinee@db:5432/matinee?sslmode=disable",
		"host=db dbname=matinee password=s3cret sslmode=disable":    "host=db dbname=matinee password=*** sslmode=disable",
		"postgres://db:5432/matinee":                                "postgres://db:5432/matinee",
	}
	for in, want := range cases {
		if got := RedactDSN(in); got != want {
			t.Errorf("RedactDSN(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(RedactDSN(in), "s3cret") {
			t.Errorf("RedactDSN(%q) leaks the password", in)
		}
	}
}

func TestSQLiteRewriteCoversTheQueryCorpus(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			"placeholders keep their numbers",
			`SELECT $2, $1, $10 FROM t WHERE a = $1`,
			`SELECT ?2, ?1, ?10 FROM t WHERE a = ?1`,
		},
		{
			"now minus interval",
			`WHERE updated_at > NOW() - INTERVAL '25 seconds'`,
			`WHERE updated_at > strftime('%Y-%m-%d %H:%M:%f','now','-25 seconds')`,
		},
		{
			"now plus interval",
			`WHERE expires_at < NOW() + INTERVAL '12 hours'`,
			`WHERE expires_at < strftime('%Y-%m-%d %H:%M:%f','now','+12 hours')`,
		},
		{
			"bare now and current timestamp",
			`SET updated_at = NOW(), created_at = CURRENT_TIMESTAMP`,
			`SET updated_at = strftime('%Y-%m-%d %H:%M:%f','now'), created_at = strftime('%Y-%m-%d %H:%M:%f','now')`,
		},
		{
			"greatest and least",
			`SELECT GREATEST(a, b), LEAST(c, d)`,
			`SELECT max(a, b), min(c, d)`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteSQLite(tc.in); got != tc.want {
				t.Fatalf("rewrite\n  in   %s\n  got  %s\n  want %s", tc.in, got, tc.want)
			}
		})
	}
}

// Default ids must be canonical UUID text and default timestamps must compare against Go-bound times
func TestSQLiteSchemaBuildsAndBehaves(t *testing.T) {
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "schema.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := RunMigrations(db); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("migrations are not idempotent: %v", err)
	}

	var id string
	err = db.QueryRow(`INSERT INTO users (username, email, password_hash) VALUES ('u', 'u@example.test', 'x') RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatalf("insert with generated id: %v", err)
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		t.Fatalf("generated id %q is not canonical UUID text: %v", id, err)
	}

	var created time.Time
	if err := db.QueryRow(`SELECT created_at FROM users WHERE id = $1`, id).Scan(&created); err != nil {
		t.Fatalf("scan default timestamp: %v", err)
	}
	if d := time.Since(created); d < 0 || d > time.Minute {
		t.Fatalf("default created_at %v is not near now", created)
	}

	var isRecent bool
	if err := db.QueryRow(`SELECT created_at > NOW() - INTERVAL '5 minutes' FROM users WHERE id = $1`, id).Scan(&isRecent); err != nil || !isRecent {
		t.Fatalf("SQL default and rewritten NOW() do not compare: recent=%v err=%v", isRecent, err)
	}
	bound := time.Now().UTC().Add(-time.Hour)
	if err := db.QueryRow(`SELECT created_at > $1 FROM users WHERE id = $2`, bound, id).Scan(&isRecent); err != nil || !isRecent {
		t.Fatalf("Go-bound time and stored text do not compare: recent=%v err=%v", isRecent, err)
	}
}

// migrate-db copies the tables it names, so a table missing from its list silently loses its data
func TestMigratedTablesMatchTheSchema(t *testing.T) {
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "tables.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := RunMigrations(db); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	// The trigram indexes rebuild from their tables and each database stamps its own schema_version, so neither is copied
	rows, err := db.Query(`SELECT name FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'media_files_search%' AND name NOT LIKE 'tv_episodes_search%' AND name <> 'schema_version'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer rows.Close()
	inSchema := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		inSchema[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list tables: %v", err)
	}

	listed := map[string]bool{}
	for _, name := range migratedTables {
		listed[name] = true
		if !inSchema[name] {
			t.Errorf("migratedTables names %s, which the schema does not create", name)
		}
	}
	for name := range inSchema {
		if !listed[name] {
			t.Errorf("the schema creates %s, which migratedTables does not copy", name)
		}
	}
}

func TestSQLiteTimestampsSurviveEveryBindingShape(t *testing.T) {
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "time.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE stamps (id INTEGER PRIMARY KEY, at TIMESTAMP, tag TEXT)`); err != nil {
		t.Fatal(err)
	}

	want := time.Date(2020, 5, 1, 12, 30, 0, 0, time.UTC)
	pointer := want.Add(time.Hour)
	nullable := sql.NullTime{Time: want.Add(2 * time.Hour), Valid: true}
	for _, shape := range []struct {
		tag   string
		value any
	}{
		{"direct", want},
		{"pointer", &pointer},
		{"nulltime", nullable},
		{"null", sql.NullTime{}},
	} {
		if _, err := db.Exec(`INSERT INTO stamps (at, tag) VALUES ($1, $2)`, shape.value, shape.tag); err != nil {
			t.Fatalf("insert %s: %v", shape.tag, err)
		}
	}

	for _, shape := range []struct {
		tag  string
		want time.Time
	}{{"direct", want}, {"pointer", pointer}, {"nulltime", nullable.Time}} {
		var got time.Time
		if err := db.QueryRow(`SELECT at FROM stamps WHERE tag = $1`, shape.tag).Scan(&got); err != nil {
			t.Fatalf("scan %s: %v", shape.tag, err)
		}
		if !got.Equal(shape.want) {
			t.Errorf("%s round trip = %v, want %v", shape.tag, got, shape.want)
		}
	}

	var nullRow sql.NullTime
	if err := db.QueryRow(`SELECT at FROM stamps WHERE tag = 'null'`).Scan(&nullRow); err != nil {
		t.Fatalf("scan null: %v", err)
	}
	if nullRow.Valid {
		t.Errorf("an invalid sql.NullTime came back as %v", nullRow.Time)
	}

	// Without a declared type on the aggregate the automatic scans and the activity panels break
	var newest sql.NullTime
	if err := db.QueryRow(`SELECT MAX(at) FROM stamps`).Scan(&newest); err != nil {
		t.Fatalf("scan MAX(at): %v", err)
	}
	if !newest.Valid || !newest.Time.Equal(nullable.Time) {
		t.Errorf("MAX(at) = %v valid=%v, want %v", newest.Time, newest.Valid, nullable.Time)
	}
}

// The trigram index must follow every media_files write and match the same rows as the folded LIKE, mid-word and across Unicode case
func TestSQLiteTrackSearchIndex(t *testing.T) {
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := RunMigrations(db); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	var mediaID string
	if err := db.QueryRow(`INSERT INTO media (title, media_type) VALUES ('Album', 'music') RETURNING id`).Scan(&mediaID); err != nil {
		t.Fatalf("seed media: %v", err)
	}
	seed := func(path, title, artist string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO media_files (media_id, file_path, title, artist) VALUES ($1, $2, $3, $4)`,
			mediaID, path, title, artist); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	seed("a/1.flac", "Der Überläufer", "Die Ärzte")
	seed("a/2.flac", "Terminator Theme", "Brad Fiedel")
	seed("a/3.flac", "Shout", "Tears for Fears")

	search := func(term string) []string {
		t.Helper()
		pred, predArgs := TrackSearchPredicate("mf", 1, term)
		rows, err := db.Query(`SELECT mf.title FROM media_files mf WHERE `+pred+` ORDER BY mf.title`, predArgs...)
		if err != nil {
			t.Fatalf("search %q: %v", term, err)
		}
		defer rows.Close()
		var titles []string
		for rows.Next() {
			var title string
			if err := rows.Scan(&title); err != nil {
				t.Fatalf("search %q: %v", term, err)
			}
			titles = append(titles, title)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("search %q: %v", term, err)
		}
		return titles
	}

	cases := map[string][]string{
		"ÜBERLÄUFER": {"Der Überläufer"},
		"ärzte":      {"Der Überläufer"},
		"mina":       {"Terminator Theme"},
		"sh":         {"Shout"},
		"fiedel":     {"Terminator Theme"},
	}
	for term, want := range cases {
		if got := search(term); !slices.Equal(got, want) {
			t.Errorf("search %q = %v, want %v", term, got, want)
		}
	}

	if _, err := db.Exec(`UPDATE media_files SET title = 'Renamed Track' WHERE title = 'Shout'`); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := search("renamed"); !slices.Equal(got, []string{"Renamed Track"}) {
		t.Errorf("the index missed an update, search renamed = %v", got)
	}
	if got := search("shout"); len(got) != 0 {
		t.Errorf("the index still matches the old title: %v", got)
	}
	if _, err := db.Exec(`DELETE FROM media_files WHERE title = 'Renamed Track'`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := search("renamed"); len(got) != 0 {
		t.Errorf("the index still matches a deleted row: %v", got)
	}

	// Index content that disagrees, as after a manual VACUUM, must heal on the next migration run
	if _, err := db.Exec(`DELETE FROM media_files_search WHERE media_files_search MATCH '"terminator"'`); err == nil {
		if err := RunMigrations(db); err != nil {
			t.Fatalf("re-run migrations: %v", err)
		}
		if got := search("terminator"); !slices.Equal(got, []string{"Terminator Theme"}) {
			t.Errorf("the rebuild did not restore the index, got %v", got)
		}
	}
}

func TestSQLiteFoldAndRegexpReplace(t *testing.T) {
	db, err := NewConnection("sqlite://" + filepath.Join(t.TempDir(), "fn.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	var folded string
	if err := db.QueryRow(`SELECT ufold('Überläufer')`).Scan(&folded); err != nil {
		t.Fatalf("ufold: %v", err)
	}
	if folded != strings.ToLower("Überläufer") {
		t.Fatalf("ufold = %q", folded)
	}

	// First match only and case-insensitive, like the Postgres regexp_replace
	var sorted string
	err = db.QueryRow(`SELECT regexp_replace('The The Matrix', '^(the|a|an)\s+', '', 'i')`).Scan(&sorted)
	if err != nil {
		t.Fatalf("regexp_replace: %v", err)
	}
	if sorted != "The Matrix" {
		t.Fatalf("regexp_replace stripped more than the first match: %q", sorted)
	}
}
