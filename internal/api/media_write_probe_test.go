// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the media write probe, since a read-only media mount is how Matinee ships

package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/models"
)

func TestMetadataStaysOutOfTheMediaTreeByDefault(t *testing.T) {
	settings := defaultMetadataSettings()
	if writesBesideMedia(settings) {
		t.Fatalf("defaults %q with sidecars %t write into a media tree the shipped mounts keep read-only", settings.StoreMode, settings.WriteNFO)
	}
}

func TestSavingBesideMediaIsCheckedAgainstTheLibraryRoots(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only directory mode")
	}
	for _, tc := range []struct {
		name     string
		settings models.MetadataSettings
		mode     os.FileMode
		want     int
	}{
		{"cache storage never looks at the media tree", models.MetadataSettings{StoreMode: "cache"}, 0o555, 0},
		{"local storage on a writable root is fine", models.MetadataSettings{StoreMode: "local"}, 0o755, 0},
		{"local storage on a read-only root is reported", models.MetadataSettings{StoreMode: "local"}, 0o555, 1},
		{"sidecars alone write beside the media too", models.MetadataSettings{StoreMode: "cache", WriteNFO: true}, 0o555, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			root := t.TempDir()
			f.server.config.MediaPath = root
			library := f.seedLibrary(t, true)
			dir := filepath.Join(root, "films")
			if err := os.Mkdir(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'films')`, library)
			f.server.metadataSettings.set(tc.settings)

			got, err := f.server.unwritableLibraryRoots(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want || (tc.want == 1 && got[0] != dir) {
				t.Fatalf("unwritable roots = %v, want %d", got, tc.want)
			}
			alerted := false
			for _, entry := range logbuffer.RecentAlerts(time.Hour) {
				alerted = alerted || strings.Contains(entry.Message, dir)
			}
			if alerted != (tc.want == 1) {
				t.Fatalf("admin alert raised = %t for %v", alerted, got)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("the probe left %d files in the library", len(entries))
			}
		})
	}
}
