// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests which artwork names a sidecar may point at, since the scanner trusts this resolver to refuse an address or a file outside the library

package api

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
)

func TestOnlyAFileInsideTheMediaOrCacheFolderBecomesAnAssetURL(t *testing.T) {
	root := t.TempDir()
	media, cache, outside := filepath.Join(root, "media"), filepath.Join(root, "cache"), filepath.Join(root, "outside")
	season := filepath.Join(media, "tv", "Show", "Season 1")
	for _, file := range []string{filepath.Join(season, "still.jpg"), filepath.Join(cache, "images", "still.jpg"), filepath.Join(outside, "secret.jpg")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	server := &Server{config: &config.Config{MediaPath: media, MetadataCachePath: cache}}
	cached := filepath.Join(cache, "images", "still.jpg")
	for _, tc := range []struct {
		name      string
		candidate string
		want      string
	}{
		{"a name beside the episode", "still.jpg", "/api/assets?path=" + url.QueryEscape("tv/Show/Season 1/still.jpg")},
		{"a path into the metadata cache", cached, "/api/assets?path=" + url.QueryEscape(cached)},
		{"a provider address", "https://image.example/still.jpg", ""},
		{"a name without a file", "gone.jpg", ""},
		{"a path that climbs out of the media folder", "../../../../outside/secret.jpg", ""},
		{"an absolute path outside both folders", filepath.Join(outside, "secret.jpg"), ""},
		{"an empty name", "  ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			if answer := server.assetURLFromPath(season, tc.candidate); answer != nil {
				got = *answer
			}
			if got != tc.want {
				t.Errorf("asset URL = %q, want %q", got, tc.want)
			}
		})
	}
}
