// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the per-type grading that decides what counts as complete, what the retry sweep revisits and what the review queue shows

package scanner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestMetadataGradingPerType(t *testing.T) {
	r, library := newTestScanner(t, "movie")
	set := func(title string, mediaType string, columns string) string {
		t.Helper()
		id := insertMedia(t, r, library, title, mediaType, "x/"+title+".mkv")
		if columns != "" {
			if _, err := r.deps.DB.Exec(`UPDATE media SET `+columns+` WHERE id = $1`, id); err != nil {
				t.Fatalf("%s: %v", title, err)
			}
		}
		return id.String()
	}
	status := func(id string) string {
		var s string
		if err := r.deps.DB.QueryRow(`SELECT metadata_status FROM media WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("status: %v", err)
		}
		return s
	}
	cases := []struct {
		name     string
		id       string
		complete bool
		graded   string
	}{
		{"a movie with id, overview and poster is complete and matched",
			set("m1", "movie", `tmdb_id = 1, overview = 'plot', poster_url = '/p.jpg'`), true, "matched"},
		{"a movie without an overview is partial",
			set("m2", "movie", `tmdb_id = 2, poster_url = '/p.jpg'`), false, "partial"},
		{"a movie without a poster is partial",
			set("m3", "movie", `tmdb_id = 3, overview = 'plot'`), false, "partial"},
		{"a series needs the overview too",
			set("s1", "tv_series", `tvdb_id = 4, poster_url = '/p.jpg'`), false, "partial"},
		{"a documentary is excused from the overview",
			set("d1", "documentary", `tmdb_id = 5, poster_url = '/p.jpg'`), true, "matched"},
		{"a documentary series is excused from the overview",
			set("d2", "documentary_series", `tmdb_id = 6, poster_url = '/p.jpg'`), true, "matched"},
		{"a locked row grades matched no matter what it holds",
			set("l1", "movie", `metadata_locked = TRUE`), false, "matched"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.mediaMetadataComplete(mustUUID(t, tc.id)); got != tc.complete {
				t.Errorf("complete = %v, want %v", got, tc.complete)
			}
			r.MarkMetadataAttempt(mustUUID(t, tc.id), nil)
			if got := status(tc.id); got != tc.graded {
				t.Errorf("status after a successful attempt = %q, want %q", got, tc.graded)
			}
		})
	}

	failed := set("f1", "movie", `tmdb_id = 9, overview = 'plot', poster_url = '/p.jpg'`)
	r.MarkMetadataAttempt(mustUUID(t, failed), errors.New("provider down"))
	if got := status(failed); got != "unmatched" {
		t.Errorf("a failed attempt grades %q, want unmatched", got)
	}
}

func TestAlbumGradingPerKind(t *testing.T) {
	r, library := newTestScanner(t, "audiobooks")
	set := func(title string, mediaType string, columns string) string {
		t.Helper()
		id := insertMedia(t, r, library, title, mediaType, "x/"+title+"/01.mp3")
		if _, err := r.deps.DB.Exec(`UPDATE media SET `+columns+` WHERE id = $1`, id); err != nil {
			t.Fatalf("%s: %v", title, err)
		}
		return id.String()
	}
	withGenre := func(id string) string {
		t.Helper()
		apply := metadata.ApplyContext{Context: context.Background(), DB: r.deps.DB}
		if err := apply.ApplyGenres(mustUUID(t, id), []string{"Rock"}, false); err != nil {
			t.Fatalf("genre: %v", err)
		}
		return id
	}
	cases := []struct {
		name     string
		id       string
		complete bool
	}{
		{"a music album with a release id, a cover and a genre is complete without an overview",
			withGenre(set("a1", "music", `musicbrainz_id = 'mb', poster_url = '/c.jpg'`)), true},
		{"a music album without a genre is not complete",
			set("a2", "music", `musicbrainz_id = 'mb', poster_url = '/c.jpg'`), false},
		{"an audiobook matched to a catalog is complete without an overview",
			set("b1", "audiobook", `audible_asin = 'B0', poster_url = '/c.jpg'`), true},
		{"an audiobook known only to MusicBrainz still needs an overview",
			set("b2", "audiobook", `musicbrainz_id = 'mb', poster_url = '/c.jpg'`), false},
		{"a cover alone is not a match",
			set("b3", "audiobook", `poster_url = '/c.jpg'`), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.albumMetadataComplete(mustUUID(t, tc.id)); got != tc.complete {
				t.Errorf("complete = %v, want %v", got, tc.complete)
			}
		})
	}
}

func mustUUID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("uuid %q: %v", s, err)
	}
	return id
}

func TestABusyProviderLeavesTheGradeAlone(t *testing.T) {
	r, library := newTestScanner(t, "audiobooks")
	matched := insertMedia(t, r, library, "Der kleine Muck", "audiobook", "books/Muck/01.mp3")
	if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_status = 'matched', metadata_attempted_at = NULL WHERE id = $1`, matched); err != nil {
		t.Fatal(err)
	}
	grade := func() (string, bool) {
		var status string
		var attempted bool
		if err := r.deps.DB.QueryRow(`SELECT metadata_status, metadata_attempted_at IS NOT NULL FROM media WHERE id = $1`, matched).Scan(&status, &attempted); err != nil {
			t.Fatal(err)
		}
		return status, attempted
	}

	busy := fmt.Errorf("musicbrainz.org is not asked again: %w", metadata.ErrProviderBusy)
	err := r.runMetadataFetch(context.Background(), matched, library, false, func(models.MetadataSettings, metadata.ApplyContext) error { return busy })
	if !errors.Is(err, metadata.ErrProviderBusy) {
		t.Fatalf("err = %v, want the busy error handed back", err)
	}
	if status, attempted := grade(); status != "matched" || attempted {
		t.Errorf("after a busy provider the item is %s, attempted %v, want it untouched", status, attempted)
	}

	_ = r.runMetadataFetch(context.Background(), matched, library, false, func(models.MetadataSettings, metadata.ApplyContext) error {
		return errors.New("no metadata found for album")
	})
	if status, attempted := grade(); status != "unmatched" || !attempted {
		t.Errorf("after a real miss the item is %s, attempted %v, want it graded unmatched", status, attempted)
	}
}

func TestSkippedAlbumLookupIsNotCountedAsAMatch(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	const path = "Artist/Album/Track.mp3"
	touch(t, root, path)
	insertMedia(t, r, library, "Album", "music", path)
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	var summary string
	err := r.retryUnmatchedLibraryMetadata(t.Context(), library, func(level, message string) {
		if level == "info" {
			summary = message
		}
	}, nil, time.Time{})
	if err != nil || summary != "Metadata retry complete: 0 of 1 items matched" {
		t.Fatalf("skipped album: %q, %v", summary, err)
	}
}
