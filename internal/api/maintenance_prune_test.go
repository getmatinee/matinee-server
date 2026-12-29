// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the rows the maintenance job removes because nothing reads them any more

package api

import (
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

func TestMaintenanceRemovesOnlyDeadIdentities(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(func() {
		for _, table := range []string{"devices", "device_tokens", "registration_sessions", "registration_secrets"} {
			_, _ = f.db.Exec(`DELETE FROM ` + table)
		}
	})
	liveToken, deadToken := uuid.New(), uuid.New()
	f.exec(`INSERT INTO device_tokens (id, user_id, name, token_hash, device_id) VALUES ($1, $2, 'TV', 'hash-live', 'web:tv-install')`, liveToken, f.viewer)
	old := time.Now().Add(-200 * 24 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	for id, seen := range map[string]time.Time{
		"web:tv-install":                   old,
		"dev:" + liveToken.String():        old,
		"dev:" + deadToken.String():        recent,
		"web:browser-recent":               recent,
		"web:browser-gone-for-half-a-year": old,
	} {
		f.exec(`INSERT INTO devices (device_id, user_id, last_seen_at) VALUES ($1, $2, $3)`, id, f.viewer, seen)
	}
	for id, active := range map[string]bool{
		"web:locked-browser":        true,
		"web:unlocked-browser":      false,
		"dev:" + deadToken.String(): true,
		"dev:" + liveToken.String(): true,
	} {
		f.exec(`INSERT INTO device_kids_mode (device_id, user_id, active) VALUES ($1, $2, $3)`, id, f.viewer, active)
	}
	usedSecret, openSecret, heldSecret := uuid.New(), uuid.New(), uuid.New()
	f.exec(`INSERT INTO registration_secrets (id, secret_hash, secret_encrypted, used_at) VALUES ($1, 'h1', 'e', NOW())`, usedSecret)
	f.exec(`INSERT INTO registration_secrets (id, secret_hash, secret_encrypted) VALUES ($1, 'h2', 'e')`, openSecret)
	f.exec(`INSERT INTO registration_secrets (id, secret_hash, secret_encrypted, used_at) VALUES ($1, 'h3', 'e', NOW())`, heldSecret)
	f.exec(`INSERT INTO registration_sessions (registration_secret_id, expires_at) VALUES ($1, $2)`, heldSecret, time.Now().Add(time.Hour))

	f.server.pruneStaleIdentities()

	remaining := func(query string) map[string]bool {
		t.Helper()
		rows, err := f.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	devices := remaining(`SELECT device_id FROM devices`)
	for id, want := range map[string]bool{
		"web:tv-install": true, "dev:" + liveToken.String(): true, "web:browser-recent": true,
		"dev:" + deadToken.String(): false, "web:browser-gone-for-half-a-year": false,
	} {
		if devices[id] != want {
			t.Errorf("device %s kept = %v, want %v", id, devices[id], want)
		}
	}
	kids := remaining(`SELECT device_id FROM device_kids_mode`)
	for id, want := range map[string]bool{
		"web:locked-browser": true, "dev:" + liveToken.String(): true,
		"web:unlocked-browser": false, "dev:" + deadToken.String(): false,
	} {
		if kids[id] != want {
			t.Errorf("kids mode row %s kept = %v, want %v", id, kids[id], want)
		}
	}
	secrets := remaining(`SELECT CAST(id AS TEXT) FROM registration_secrets`)
	if secrets[usedSecret.String()] || !secrets[openSecret.String()] || !secrets[heldSecret.String()] {
		t.Errorf("secrets = %v, want the open and the held one only", secrets)
	}
}

func TestMaintenanceRemovesArtistsNothingNames(t *testing.T) {
	f := newAuthzFixture(t)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM artists`) })
	library := f.seedLibrary(t, true)
	album := f.seedMedia(t, library, "music")
	f.exec(`UPDATE media SET album_artist = 'Rammstein' WHERE id = $1`, album)
	track := f.seedFile(t, album, 1)
	f.exec(`UPDATE media_files SET artist = 'Guest Singer' WHERE id = $1`, track)
	old := time.Now().Add(-60 * 24 * time.Hour)
	for name, fetched := range map[string]time.Time{"Rammstein": old, "Guest Singer": old, "Gone Band": old, "New Band": time.Now()} {
		f.exec(`INSERT INTO artists (name_key, name, fetched_at) VALUES ($1, $2, $3)`, metadata.ArtistKey(name), name, fetched)
	}

	f.server.cleanupOrphanedArtists()

	for name, want := range map[string]bool{"Rammstein": true, "Guest Singer": true, "New Band": true, "Gone Band": false} {
		var n int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM artists WHERE name_key = $1`, metadata.ArtistKey(name)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (n == 1) != want {
			t.Errorf("artist %s kept = %v, want %v", name, n == 1, want)
		}
	}
}
