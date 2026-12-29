// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Which names may start a scan, an allow-list so the files Matinee writes beside media never do

package fswatch

import (
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediatype"
)

// Matinee writes NFO, artwork and lyrics beside media, so only names a scan indexes may start one
func countsAsMedia(libraryType, name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	if mediatype.ShouldIndex(libraryType, name) {
		return true
	}
	if mediatype.IsAudioLibrary(libraryType) {
		return false
	}
	return mediatype.IsSubtitleFile(name) || (mediatype.IsVideoFile(name) && mediatype.ExtraFileType(name) != "")
}

// Extras folders stay watched, since a trailer dropped into one is a change the title shows
func prunedDir(libraryType, name string) bool {
	return mediatype.IsIgnoredDir(name) || (!mediatype.IsAudioLibrary(libraryType) && mediatype.IsSampleDir(name))
}
