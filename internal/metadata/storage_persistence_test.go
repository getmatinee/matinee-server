// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sidecar publication and artwork storage boundaries

package metadata

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestNFOReplacementPublishesCompleteFileAndSkipsUnchangedContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.nfo")
	if err := os.WriteFile(path, []byte("old sidecar"), 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMovieNFO(path, &MovieDetails{Title: "New title"}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("NFO rewrote the published file in place")
	}
	if after.Mode().Perm() != before.Mode().Perm() {
		t.Errorf("permissions = %o, want %o", after.Mode().Perm(), before.Mode().Perm())
	}
	stamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := writeMovieNFO(path, &MovieDetails{Title: "New title"}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	unchanged, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.ModTime().Equal(stamp) || !os.SameFile(after, unchanged) {
		t.Error("identical NFO content caused another write")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("publication left temporary files: %v, %v", entries, err)
	}
}

func TestOversizeArtworkPreservesExistingFile(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		t.Run(map[bool]string{false: "declared length", true: "streamed length"}[chunked], func(t *testing.T) {
			body := encodedImage(t, "jpeg")
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = w.Write(body)
			}))
			defer source.Close()
			path := filepath.Join(t.TempDir(), "movie.poster.jpg")
			previous := []byte("previous complete image")
			if err := os.WriteFile(path, previous, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := DownloadImage(context.Background(), source.URL, path, int64(len(body)-1)); err == nil {
				t.Error("oversize artwork was published")
			}
			stored, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(stored, previous) {
				t.Fatalf("oversize download replaced previous image: %v", err)
			}
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(entries) != 1 {
				t.Fatalf("refused download left temporary files: %v, %v", entries, err)
			}
		})
	}
}

func TestArtworkCacheSeparatesEqualBasenames(t *testing.T) {
	cache := t.TempDir()
	first := GetImagePath("/media/First Album/01.flac", "poster", "cache", cache)
	second := GetImagePath("/media/Second Album/01.flac", "poster", "cache", cache)
	if first == second {
		t.Fatal("different albums share their cached poster")
	}
	if clean := GetImagePath("/media/First Album/./01.flac", "poster", "cache", cache); clean != first {
		t.Fatalf("the same cleaned path changed its cache identity: %s", clean)
	}
}

func TestSeriesArtworkStaysInsidePortableShowFolder(t *testing.T) {
	db := dbtest.Open(t)
	libraryID, mediaID := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'local-artwork', 'tv')`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Show', 'tv_series')`, mediaID, libraryID); err != nil {
		t.Fatal(err)
	}
	show := filepath.Join(t.TempDir(), "Show")
	if err := os.Mkdir(show, 0o755); err != nil {
		t.Fatal(err)
	}
	source := serving(t, encodedImage(t, "png"))
	settings := models.MetadataSettings{StoreMode: "local", WriteNFO: true}
	apply := ApplyContext{Context: context.Background(), DB: db, WriteNFO: true, Settings: settings, Fetcher: NewMetadataFetcher(settings)}
	if err := apply.ApplyTVDetails(mediaID, show, &TVDetails{Title: "Show", PosterURL: &source.URL, BackdropURL: &source.URL}, "local"); err != nil {
		t.Fatal(err)
	}
	if len(apply.Warnings) != 0 {
		t.Fatal(apply.Warnings)
	}
	raw, err := os.ReadFile(filepath.Join(show, "tvshow.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Thumb  string `xml:"thumb"`
		Fanart string `xml:"fanart"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{doc.Thumb, doc.Fanart} {
		if path == "" || filepath.Base(path) != path {
			t.Fatalf("series sidecar refers outside its own folder: %q", path)
		}
		if _, err := os.Stat(filepath.Join(show, path)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAlbumSidecarRemainsUntouchedWhenTracksCannotBeRead(t *testing.T) {
	db := dbtest.Open(t)
	libraryID, mediaID := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'sidecar-read-error', 'music')`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Album', 'music')`, mediaID, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE media_files RENAME TO hidden_media_files`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`ALTER TABLE hidden_media_files RENAME TO media_files`); err != nil {
			t.Error(err)
		}
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "album.nfo")
	previous := []byte("<album><title>Preserved album</title></album>")
	if err := os.WriteFile(path, previous, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAlbumNFOFromDB(t.Context(), db, mediaID, filepath.Join(dir, "track.flac"), ArtworkPaths{}, FillNFO); err == nil {
		t.Error("track read failure did not prevent sidecar update")
	}
	stored, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(stored, previous) {
		t.Fatalf("incomplete catalog read replaced sidecar: %v", err)
	}
}

func TestConcurrentArtworkDownloadsPublishSeparateTemporaryFiles(t *testing.T) {
	body := encodedImage(t, "jpeg")
	release := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body[:sniffBytes])
		w.(http.Flusher).Flush()
		<-release
		_, _ = w.Write(body[sniffBytes:])
	}))
	defer source.Close()
	path := filepath.Join(t.TempDir(), "poster.jpg")
	errors := make(chan error, 2)
	for range 2 {
		go func() { _, err := DownloadImage(context.Background(), source.URL, path, MaxImageBytes); errors <- err }()
	}
	deadline := time.Now().Add(2 * time.Second)
	var temporary []string
	for time.Now().Before(deadline) {
		temporary, _ = filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp"))
		if len(temporary) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	for range 2 {
		if err := <-errors; err != nil {
			t.Errorf("concurrent download: %v", err)
		}
	}
	if len(temporary) != 2 {
		t.Errorf("concurrent downloads shared %d temporary files, want 2", len(temporary))
	}
	stored, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(stored, body) {
		t.Fatalf("concurrent download published incomplete image: %v", err)
	}
}

func TestEpisodeSidecarReferencesStoredArtworkInBothStorageModes(t *testing.T) {
	for _, mode := range []string{"local", "cache"} {
		t.Run(mode, func(t *testing.T) {
			settings := models.MetadataSettings{StoreMode: mode, WriteNFO: true}
			apply := ApplyContext{Context: context.Background(), DB: dbtest.Open(t), Settings: settings, CacheDir: t.TempDir(), WriteNFO: true, Fetcher: NewMetadataFetcher(settings), AssetURL: func(base, path string) *string { return &path }}
			episodeID := seedEpisode(t, apply, "Episode", "Plot")
			source := serving(t, encodedImage(t, "png"))
			details := episodeDetails()
			details.StillURL = &source.URL
			path := filepath.Join(t.TempDir(), "episode.mkv")
			if err := apply.ApplyEpisodeDetails(episodeID, path, details, ReplaceEpisodeDetails); err != nil {
				t.Fatal(err)
			}
			if len(apply.Warnings) != 0 {
				t.Fatal(apply.Warnings)
			}
			raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), "episode.nfo"))
			if err != nil {
				t.Fatal(err)
			}
			var doc episodeNFO
			if err := xml.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), localThumb(doc.Thumbs)))
			if resolved != readEpisode(t, apply, episodeID).still {
				t.Fatalf("sidecar resolves to %s instead of stored image %s", resolved, readEpisode(t, apply, episodeID).still)
			}
			if _, err := os.Stat(resolved); err != nil {
				t.Fatal(err)
			}
		})
	}
}
