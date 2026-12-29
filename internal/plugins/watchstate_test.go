// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the watch-state host API an importer writes through

package plugins

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

// The server caches what it last wrote per user, and an import writes around that cache, so the server must hear of it
func TestAnImportedWatchStateReachesTheServerCaches(t *testing.T) {
	db := dbtest.Open(t)
	user, library, media, file := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO users (id, username, email, password_hash) VALUES ($1, 'importer', 'importer@example.test', 'x')`, []any{user}},
		{`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'import', 'movie')`, []any{library}},
		{`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Imported', 'movie')`, []any{media, library}},
		{`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, 'movies/imported.mkv', 3600)`, []any{file, media}},
	} {
		if _, err := db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	var told []uuid.UUID
	m := NewManager(Deps{DB: db, Dir: t.TempDir(), WatchChanged: func(id uuid.UUID) { told = append(told, id) }})
	dir := t.TempDir()
	script := fmt.Sprintf(`matinee.watch.setState(%q, %q, { watched: true })`, user, file)
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	inst, err := newInstance(m, dir, Manifest{ID: "importer", Name: "Importer", Version: "1.0.0", Main: "main.js", Scopes: []string{"watch-states"}}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(inst.close)

	var watched bool
	if err := db.QueryRow(`SELECT watched FROM playback_state WHERE user_id = $1 AND media_file_id = $2`, user, file).Scan(&watched); err != nil || !watched {
		t.Fatalf("the import was not stored, watched=%v err=%v", watched, err)
	}
	if len(told) != 1 || told[0] != user {
		t.Errorf("listener heard %v, want the importing user once", told)
	}

	if _, err := inst.vm.RunString(fmt.Sprintf(`matinee.watch.setState(%q, %q, { watched: false, positionSeconds: 0 })`, user, file)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM playback_state`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows are left for a title nobody started, err %v", left, err)
	}
}
