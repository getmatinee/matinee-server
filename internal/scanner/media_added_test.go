// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the media.added event the plugins subscribe to

package scanner

import (
	"context"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

// Every library type announces its new top-level items once, and a rescan announces nothing
func TestEveryLibraryTypeAnnouncesNewItems(t *testing.T) {
	cases := []struct {
		libraryType, folder, file, wantType string
		scan                                func(*Scanner, *models.Library) error
	}{
		{"tv", "tv", "tv/Some Show/Season 1/S01E01.mkv", "tv_series", func(r *Scanner, l *models.Library) error {
			return r.scanTVLibrary(context.Background(), l, quietLogger(), nil)
		}},
		{"music", "music", "music/Some Album/01 Track.flac", "music", func(r *Scanner, l *models.Library) error {
			return r.scanMusicLibrary(context.Background(), l, quietLogger(), nil)
		}},
		{"audiobooks", "audiobooks", "audiobooks/Some Book/01 Chapter.mp3", "audiobook", func(r *Scanner, l *models.Library) error {
			return r.scanMusicLibrary(context.Background(), l, quietLogger(), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.libraryType, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, tc.libraryType)
			library.Paths = []models.LibraryPath{{Path: tc.folder}}
			touch(t, root, tc.file)
			var added []map[string]any
			r.deps.Emit = func(event string, payload map[string]any) {
				if event == "media.added" {
					added = append(added, payload)
				}
			}
			if err := tc.scan(r, library); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(added) != 1 || added[0]["media_type"] != tc.wantType || added[0]["library_id"] != library.ID.String() {
				t.Fatalf("media.added = %v, want one %s", added, tc.wantType)
			}
			if err := tc.scan(r, library); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			if len(added) != 1 {
				t.Errorf("the rescan announced %d more items", len(added)-1)
			}
		})
	}
}
