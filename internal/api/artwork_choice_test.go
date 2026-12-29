// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The artwork picker offers the files in the media folder, and a picked image stays until an admin removes it

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type pickedArtwork struct {
	url    string
	chosen bool
}

func (f *authzFixture) poster(t *testing.T, mediaID uuid.UUID) pickedArtwork {
	t.Helper()
	var got pickedArtwork
	if err := f.db.QueryRow(`SELECT COALESCE(poster_url, ''), poster_chosen FROM media WHERE id = $1`, mediaID).Scan(&got.url, &got.chosen); err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *authzFixture) pickImage(t *testing.T, mediaID uuid.UUID, imageURL string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"type": "poster", "image_url": imageURL})
	if err != nil {
		t.Fatal(err)
	}
	return f.do(t, http.MethodPost, "/api/admin/media/"+mediaID.String()+"/images", string(payload), f.adminToken, false)
}

func TestPickedArtworkSticksAndLocalFilesAreOffered(t *testing.T) {
	f := newAuthzFixture(t)
	saveBesideMedia(f)
	root := t.TempDir()
	f.server.config.MediaPath = root
	f.server.config.MetadataCachePath = t.TempDir()
	libraryID := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, libraryID, "audiobook")
	fileID := f.seedFile(t, mediaID, 1)
	dir := filepath.Join(root, "Book")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET file_path = 'Book/track.m4b' WHERE id = $1`, fileID)
	writeImage(t, filepath.Join(dir, "cover.jpg"), 8, 8)
	if err := os.WriteFile(filepath.Join(dir, "track.m4b"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	response := f.do(t, http.MethodGet, "/api/admin/media/"+mediaID.String()+"/images?type=poster", "", f.adminToken, false)
	if response.Code != http.StatusOK {
		t.Fatalf("list images = %d, %s", response.Code, response.Body.String())
	}
	var listed struct {
		Images []struct {
			URL    string `json:"url"`
			Source string `json:"source"`
		} `json:"images"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Images) == 0 || listed.Images[0].Source != "local" || !strings.Contains(listed.Images[0].URL, "cover.jpg") {
		t.Fatalf("candidates = %+v, want the folder's cover.jpg offered first", listed.Images)
	}
	localURL := listed.Images[0].URL

	if response := f.pickImage(t, mediaID, localURL); response.Code != http.StatusOK {
		t.Fatalf("pick local cover = %d, %s", response.Code, response.Body.String())
	}
	if got := f.poster(t, mediaID); got.url != localURL || !got.chosen {
		t.Errorf("after picking the local file the poster is %+v, want it chosen as it lies", got)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "track.poster.*")); len(matches) != 0 {
		t.Errorf("picking a local file copied it to %v", matches)
	}

	for name, bad := range map[string]string{
		"outside the media root": "/api/assets?path=..%2F..%2Fetc%2Fpasswd.jpg",
		"not an artwork file":    "/api/assets?path=Book%2Ftrack.m4b",
		"missing file":           "/api/assets?path=Book%2Fgone.jpg",
	} {
		if response := f.pickImage(t, mediaID, bad); response.Code != http.StatusBadRequest {
			t.Errorf("%s: pick = %d, want 400", name, response.Code)
		}
	}

	imagePath := filepath.Join(t.TempDir(), "image.png")
	writeImage(t, imagePath, 8, 8)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, imagePath) }))
	defer source.Close()
	if response := f.pickImage(t, mediaID, source.URL); response.Code != http.StatusOK {
		t.Fatalf("pick provider image = %d, %s", response.Code, response.Body.String())
	}
	if got := f.poster(t, mediaID); !strings.Contains(got.url, "poster") || !got.chosen {
		t.Errorf("after picking a provider image the poster is %+v, want the downloaded file, chosen", got)
	}

	if response := f.do(t, http.MethodDelete, "/api/admin/media/"+mediaID.String()+"/images?type=poster", "", f.adminToken, false); response.Code != http.StatusOK {
		t.Fatalf("remove = %d", response.Code)
	}
	if got := f.poster(t, mediaID); got.url != "" || got.chosen {
		t.Errorf("after removal the poster is %+v, want it empty and back to the automatic rules", got)
	}
}

func TestAFilmWithoutAProviderIDStillOffersItsLocalPoster(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	libraryID := f.seedLibrary(t, true)
	mediaID := f.seedMedia(t, libraryID, "movie")
	fileID := f.seedFile(t, mediaID, 1)
	dir := filepath.Join(root, "Film")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET file_path = 'Film/film.mkv' WHERE id = $1`, fileID)
	writeImage(t, filepath.Join(dir, "poster.jpg"), 8, 8)

	response := f.do(t, http.MethodGet, "/api/admin/media/"+mediaID.String()+"/images?type=poster", "", f.adminToken, false)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "poster.jpg") {
		t.Fatalf("list images = %d, %s, want the local poster instead of a TMDB error", response.Code, response.Body.String())
	}
}
