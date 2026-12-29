// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package mediatype groups the catalogued media and library types
package mediatype

import (
	"fmt"
	"path/filepath"
	"strings"
)

func IsVideoFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".m4v", ".webm", ".ts", ".m2ts", ".mts",
		".mpg", ".mpeg", ".vob", ".ogv", ".divx", ".asf", ".rmvb", ".3gp":
		return true
	default:
		return false
	}
}

// The extensions an audio library indexes, which also mark a file as audio before any probe
func IsAudioFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3", ".flac", ".aac", ".wav", ".m4a", ".m4b", ".ogg", ".opus":
		return true
	default:
		return false
	}
}

func IsSeries(t string) bool {
	return strings.EqualFold(t, "tv_series") || strings.EqualFold(t, "documentary_series")
}

func IsFilm(t string) bool {
	return strings.EqualFold(t, "movie") || strings.EqualFold(t, "documentary")
}

func IsVisual(t string) bool {
	return IsFilm(t) || IsSeries(t)
}

func IsAlbum(t string) bool {
	return strings.EqualFold(t, "music") || strings.EqualFold(t, "audiobook")
}

func IsAudiobook(t string) bool {
	return strings.EqualFold(t, "audiobook")
}

func IsMusic(t string) bool {
	return strings.EqualFold(t, "music")
}

// The library types the libraries table accepts
func LibraryTypes() []string {
	return []string{"movie", "tv", "music", "audiobooks", "other", "documentary"}
}

func IsAudioLibrary(libraryType string) bool {
	return strings.EqualFold(libraryType, "music") || strings.EqualFold(libraryType, "audiobooks")
}

const SeasonWordPattern = `season|staffel|saison|stagione|temporada|series`
const (
	FilmSQL        = "('movie', 'documentary')"
	SeriesSQL      = "('tv_series', 'documentary_series')"
	AudioSQL       = "('music', 'audiobook')"
	DocumentarySQL = "('documentary', 'documentary_series')"
	VisualSQL      = "('movie', 'tv_series', 'documentary', 'documentary_series')"
	AllSQL         = "('movie', 'tv_series', 'documentary', 'documentary_series', 'music', 'audiobook')"
)

func FilmTypes() []string {
	return []string{"movie", "documentary"}
}

func SeriesTypes() []string {
	return []string{"tv_series", "documentary_series"}
}

func AllTypes() []string {
	return []string{"movie", "tv_series", "documentary", "documentary_series", "music", "audiobook"}
}

func PartOrderBy(alias string) string {
	return fmt.Sprintf("COALESCE(%[1]s.disc_number, 1), COALESCE(%[1]s.track_number, 9999), %[1]s.file_path", alias)
}

func PartOrderTuple(alias string) string {
	return "(" + PartOrderBy(alias) + ")"
}
