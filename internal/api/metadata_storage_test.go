// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Manual artwork changes keep portable NFO references aligned with the stored image

package api

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// Sidecars and artwork beside the media are what an admin opts into, so a test of them says so
func saveBesideMedia(f *authzFixture) {
	settings := defaultMetadataSettings()
	settings.StoreMode, settings.WriteNFO = "local", true
	f.server.metadataSettings.set(settings)
}

func TestManualArtworkUpdatesLocalSidecar(t *testing.T) {
	for _, mediaType := range []string{"movie", "tv_series", "music", "audiobook"} {
		t.Run(mediaType, func(t *testing.T) {
			f := newAuthzFixture(t)
			saveBesideMedia(f)
			root := t.TempDir()
			f.server.config.MediaPath = root
			f.server.config.MetadataCachePath = t.TempDir()
			libraryID := f.seedLibrary(t, true)
			mediaID := f.seedMedia(t, libraryID, mediaType)
			fileID := f.seedFile(t, mediaID, 1)
			dir := filepath.Join(root, "Title")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			fileName, nfoName, element := "media.mkv", "media.nfo", "movie"
			switch mediaType {
			case "tv_series":
				nfoName, element = "tvshow.nfo", "tvshow"
				f.exec(`INSERT INTO tv_series (id, media_id, root_path) VALUES ($1, $2, 'Title')`, uuid.New(), mediaID)
			case "music", "audiobook":
				fileName, nfoName, element = "track.flac", "album.nfo", "album"
			}
			f.exec(`UPDATE media_files SET file_path = $2 WHERE id = $1`, fileID, filepath.Join("Title", fileName))
			nfoPath := filepath.Join(dir, nfoName)
			if err := os.WriteFile(nfoPath, []byte("<"+element+"><title>Title</title><thumb>old.png</thumb><foreign>keep</foreign></"+element+">"), 0o644); err != nil {
				t.Fatal(err)
			}
			imagePath := filepath.Join(t.TempDir(), "image.png")
			writeImage(t, imagePath, 8, 8)
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, imagePath) }))
			defer source.Close()
			payload, err := json.Marshal(map[string]string{"type": "poster", "image_url": source.URL})
			if err != nil {
				t.Fatal(err)
			}
			response := f.do(t, http.MethodPost, "/api/admin/media/"+mediaID.String()+"/images", string(payload), f.adminToken, false)
			if response.Code != http.StatusOK {
				t.Fatalf("image update = %d, %s", response.Code, response.Body.String())
			}
			raw, err := os.ReadFile(nfoPath)
			if err != nil {
				t.Fatal(err)
			}
			var nfo struct {
				Thumb   string `xml:"thumb"`
				Fanart  string `xml:"fanart"`
				Foreign string `xml:"foreign"`
			}
			if err := xml.Unmarshal(raw, &nfo); err != nil {
				t.Fatal(err)
			}
			if nfo.Thumb == "old.png" || nfo.Thumb == "" || filepath.Base(nfo.Thumb) != nfo.Thumb {
				t.Fatalf("sidecar thumbnail = %q, want selected image inside the title folder", nfo.Thumb)
			}
			if nfo.Foreign != "keep" {
				t.Fatal("foreign sidecar field was removed")
			}
			if _, err := os.Stat(filepath.Join(dir, nfo.Thumb)); err != nil {
				t.Fatal(err)
			}
			response = f.do(t, http.MethodDelete, "/api/admin/media/"+mediaID.String()+"/images?type=poster", "", f.adminToken, false)
			if response.Code != http.StatusOK {
				t.Fatalf("remove image = %d, %s", response.Code, response.Body.String())
			}
			raw, err = os.ReadFile(nfoPath)
			if err != nil {
				t.Fatal(err)
			}
			nfo.Thumb = ""
			if err := xml.Unmarshal(raw, &nfo); err != nil {
				t.Fatal(err)
			}
			if nfo.Thumb != "" {
				t.Fatalf("removed image remains in sidecar: %s", nfo.Thumb)
			}
			payload, err = json.Marshal(map[string]string{"type": "backdrop", "image_url": source.URL})
			if err != nil {
				t.Fatal(err)
			}
			response = f.do(t, http.MethodPost, "/api/admin/media/"+mediaID.String()+"/images", string(payload), f.adminToken, false)
			if response.Code != http.StatusOK {
				t.Fatalf("backdrop update = %d, %s", response.Code, response.Body.String())
			}
			raw, err = os.ReadFile(nfoPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := xml.Unmarshal(raw, &nfo); err != nil {
				t.Fatal(err)
			}
			if nfo.Fanart == "" {
				t.Fatal("selected backdrop is absent from sidecar")
			}
			if _, err := os.Stat(filepath.Join(dir, nfo.Fanart)); err != nil {
				t.Fatal(err)
			}
			response = f.do(t, http.MethodDelete, "/api/admin/media/"+mediaID.String()+"/images?type=backdrop", "", f.adminToken, false)
			if response.Code != http.StatusOK {
				t.Fatalf("remove backdrop = %d, %s", response.Code, response.Body.String())
			}
			raw, err = os.ReadFile(nfoPath)
			if err != nil {
				t.Fatal(err)
			}
			nfo.Fanart = ""
			if err := xml.Unmarshal(raw, &nfo); err != nil {
				t.Fatal(err)
			}
			if nfo.Fanart != "" {
				t.Fatalf("removed backdrop remains in sidecar: %s", nfo.Fanart)
			}

		})
	}
}

func TestManualArtworkReportsSidecarWriteFailure(t *testing.T) {
	f := newAuthzFixture(t)
	saveBesideMedia(f)
	root := t.TempDir()
	f.server.config.MediaPath = root
	f.server.config.MetadataCachePath = t.TempDir()
	libraryID := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, libraryID, "movie")
	fileID := f.seedFile(t, mediaID, 1)
	f.exec(`UPDATE media_files SET file_path = 'movie.mkv' WHERE id = $1`, fileID)
	if err := os.Mkdir(filepath.Join(root, "movie.nfo"), 0o755); err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(t.TempDir(), "image.png")
	writeImage(t, imagePath, 8, 8)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, imagePath) }))
	defer source.Close()
	payload, err := json.Marshal(map[string]string{"type": "poster", "image_url": source.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		response := f.do(t, method, "/api/admin/media/"+mediaID.String()+"/images?type=poster", string(payload), f.adminToken, false)
		if response.Code != http.StatusOK {
			t.Fatalf("image change = %d, %s", response.Code, response.Body.String())
		}
		var result struct {
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Warnings) == 0 {
			t.Fatalf("%s silently reported a successful sidecar write", method)
		}
	}
}
