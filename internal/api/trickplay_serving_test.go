// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Authenticated preview sheets, the crop contract a client relies on and what the endpoints refuse

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func seedSpriteTrickplay(t *testing.T, f *authzFixture, root string, library uuid.UUID, part int) (uuid.UUID, transcode.TrickplayManifest, []string) {
	t.Helper()
	fileID := seedPregenVideo(t, f, root, library, part)
	input := filepath.Join(root, "movies", fmt.Sprintf("video-%d.mkv", part))
	source, err := os.Stat(input)
	if err != nil {
		t.Fatal(err)
	}
	m := transcode.TrickplayManifest{Interval: 10, Count: 30, Width: 32, Height: 18, Columns: 5, Rows: 5, Published: time.Now().UnixNano(), SourceSize: source.Size(), SourceMTimeNano: source.ModTime().UnixNano()}
	f.exec(`UPDATE media_files SET duration_seconds = 300 WHERE id = $1`, fileID)
	var paths []string
	for i := 1; i <= 2; i++ {
		path := m.SheetPath(f.server.trickplayBaseDir(), fileID.String(), i)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeEncoded(t, path, image.NewRGBA(image.Rect(0, 0, m.Width*m.Columns, m.Height*m.Rows)))
		paths = append(paths, path)
	}
	dir := transcode.TrickplayDir(f.server.trickplayBaseDir(), fileID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return fileID, m, paths
}

func TestSpriteTrickplayServesAuthenticatedManifestAndJPEG(t *testing.T) {
	{
		{
			f, root := newPregenFixture(t)
			library := f.seedLibrary(t, true)
			fileID, stored, paths := seedSpriteTrickplay(t, f, root, library, 1)
			token, err := f.server.signStreamToken(streamTokenClaims{FileID: fileID.String(), UserID: f.viewer.String(), AuthSessionID: liveAuthSession(t, f.db, f.viewer)}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			manifestURL := "/api/trickplay/" + fileID.String() + "/manifest?token=" + token
			response := httptest.NewRecorder()
			f.server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, manifestURL, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("manifest = %d, %s", response.Code, response.Body.String())
			}
			var manifest struct {
				Ready    bool   `json:"ready"`
				Interval int    `json:"interval"`
				Count    int    `json:"count"`
				Width    int    `json:"width"`
				Height   int    `json:"height"`
				Columns  int    `json:"columns"`
				Rows     int    `json:"rows"`
				URL      string `json:"url_template"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &manifest); err != nil {
				t.Fatal(err)
			}
			if !manifest.Ready || manifest.Interval != 10 || manifest.Count != 30 || manifest.Width != 32 || manifest.Height != 18 || manifest.Columns != 5 || manifest.Rows != 5 {
				t.Fatalf("incorrect crop contract: %+v", manifest)
			}
			if !strings.Contains(manifest.URL, "{index}.jpg?v="+strconv.FormatInt(stored.Published, 10)) {
				t.Fatalf("missing image version: %s", manifest.URL)
			}
			for index := 1; index <= 2; index++ {
				url := strings.ReplaceAll(manifest.URL, "{index}", strconv.Itoa(index)) + "&token=" + token
				response = httptest.NewRecorder()
				f.server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, url, nil))
				if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/jpeg" {
					t.Fatalf("image = %d, %s", response.Code, response.Header().Get("Content-Type"))
				}
				if caching := response.Header().Get("Cache-Control"); !strings.Contains(caching, "immutable") {
					t.Fatalf("a versioned sheet is served as %q, want it kept for good", caching)
				}
				original, err := os.ReadFile(paths[index-1])
				if err != nil || !bytes.Equal(original, response.Body.Bytes()) {
					t.Fatalf("sheet was altered during serving: %v", err)
				}
				config, err := jpeg.DecodeConfig(bytes.NewReader(response.Body.Bytes()))
				if err != nil || config.Width != manifest.Width*manifest.Columns || config.Height != manifest.Height*manifest.Rows {
					t.Fatalf("sheet dimensions break crop contract: %+v, %v", config, err)
				}
			}
			f.server.streamAuthMu.Lock()
			f.server.streamAuth = map[string]streamAuthEntry{}
			f.server.streamAuthMu.Unlock()
			f.exec(`DELETE FROM library_permissions WHERE library_id = $1 AND user_id = $2`, library, f.viewer)
			response = httptest.NewRecorder()
			f.server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, strings.ReplaceAll(manifest.URL, "{index}", "1")+"&token="+token, nil))
			if response.Code != http.StatusForbidden {
				t.Fatalf("revoked preview = %d, want 403", response.Code)
			}
		}
	}
}

func TestSpriteTrickplayRejectsUnavailableAndInvalidResources(t *testing.T) {
	for _, tc := range []struct {
		name, resource string
		status         int
		mutate         func(*authzFixture, uuid.UUID, uuid.UUID)
	}{
		{"missing token", "1.jpg", http.StatusUnauthorized, nil},
		{"zero index", "0.jpg", http.StatusNotFound, nil},
		{"past final sheet", "3.jpg", http.StatusNotFound, nil},
		{"thumbnail count is not sheet count", "30.jpg", http.StatusNotFound, nil},
		{"wrong format", "1.webp", http.StatusNotFound, nil},
		{"stale version", "1.jpg?v=1", http.StatusNotFound, nil},
		{"no version", "1.jpg", http.StatusNotFound, nil},
		{"any version", "1.jpg?v=0", http.StatusNotFound, nil},
		{"disabled library", "manifest", http.StatusNotFound, func(f *authzFixture, library, _ uuid.UUID) {
			f.exec(`UPDATE libraries SET advanced_settings = '{"trickplay_enabled":false}' WHERE id = $1`, library)
		}},
		{"missing media file", "1.jpg", http.StatusNotFound, func(f *authzFixture, _, fileID uuid.UUID) {
			f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, fileID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, root := newPregenFixture(t)
			library := f.seedLibrary(t, true)
			fileID, stored, _ := seedSpriteTrickplay(t, f, root, library, 1)
			if tc.mutate != nil {
				tc.mutate(f, library, fileID)
			}
			token := f.adminToken
			if tc.name == "missing token" {
				token = ""
			}
			resource := tc.resource
			if resource != "manifest" && !strings.Contains(resource, "?") && tc.name != "no version" {
				resource += "?v=" + strconv.FormatInt(stored.Published, 10)
			}
			response := f.do(t, http.MethodGet, "/api/trickplay/"+fileID.String()+"/"+resource, "", token, false)
			if response.Code != tc.status {
				t.Fatalf("resource = %d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
		})
	}
}

func TestImageRequestDoesNotClearContentFailureBackoff(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	dir := transcode.TrickplayDir(f.server.trickplayBaseDir(), fileID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "failed")
	if err := os.WriteFile(marker, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	f.server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/trickplay/"+fileID.String()+"/1.jpg?token="+f.assetToken(t, f.adminToken), nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("image status %d", response.Code)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("image request cleared content backoff: %v", err)
	}
}

// Image URLs land in proxy logs, so an admin looks on with an asset token and a session token in the query is refused
func TestAdminPreviewsTakeAnAssetTokenNeverASessionInTheURL(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID, _, _ := seedSpriteTrickplay(t, f, root, library, 1)
	cases := []struct {
		name  string
		token string
		want  int
	}{
		{"admin asset token", f.assetToken(t, f.adminToken), http.StatusOK},
		{"admin session in the URL", f.adminToken, http.StatusUnauthorized},
		{"viewer asset token", f.assetToken(t, f.viewerToken), http.StatusUnauthorized},
	}
	for _, tc := range cases {
		response := httptest.NewRecorder()
		f.server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/trickplay/"+fileID.String()+"/manifest?token="+tc.token, nil))
		if response.Code != tc.want {
			t.Errorf("%s answered %d, want %d: %s", tc.name, response.Code, tc.want, response.Body.String())
		}
	}
}
