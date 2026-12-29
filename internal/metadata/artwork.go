// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Discovery of local poster and backdrop image files next to the media

package metadata

import (
	"os"
	"path/filepath"
	"strings"
)

type LocalArtwork struct {
	PosterPath   string
	BackdropPath string
}

// Win in this order, each in all three stored formats as the naming help in the interface promises
var posterCandidates = artworkNames("poster", "folder", "cover", "album", "front")

var backdropCandidates = artworkNames("fanart", "backdrop", "landscape")

// Names an artist folder keeps the picture of its artist under
var artistCandidates = artworkNames("folder", "artist", "poster", "thumb")

func artworkNames(stems ...string) []string {
	names := make([]string, 0, len(stems)*3)
	for _, stem := range stems {
		for _, ext := range []string{".jpg", ".png", ".webp"} {
			names = append(names, stem+ext)
		}
	}
	return names
}

func DiscoverArtwork(dir string) *LocalArtwork {
	art := &LocalArtwork{}
	if posters := LocalArtworkFiles(dir, "poster"); len(posters) > 0 {
		art.PosterPath = posters[0]
	}
	if backdrops := LocalArtworkFiles(dir, "backdrop"); len(backdrops) > 0 {
		art.BackdropPath = backdrops[0]
	}
	return art
}

// Every poster, backdrop or artist picture in dir, strongest name first. Names match case-insensitively, since folders carry Cover.JPG as often as cover.jpg
func LocalArtworkFiles(dir, kind string) []string {
	names := posterCandidates
	switch kind {
	case "backdrop":
		names = backdropCandidates
	case "artist":
		names = artistCandidates
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	byLower := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if lower := strings.ToLower(e.Name()); byLower[lower] == "" {
			byLower[lower] = e.Name()
		}
	}
	var files []string
	for _, name := range names {
		if actual := byLower[name]; actual != "" {
			files = append(files, filepath.Join(dir, actual))
		}
	}
	return files
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
