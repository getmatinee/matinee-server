// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The file and folder names a library scan indexes, keeps as a title's extras or passes over, shared by the scanner and the change watcher

package mediatype

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Hidden names include the AppleDouble companions macOS leaves on network shares, which carry a media extension and no media
func ShouldIndex(libraryType, path string) bool {
	name := filepath.Base(path)
	if strings.HasPrefix(name, ".") || filepath.Ext(name) == "" {
		return false
	}
	if IsAudioLibrary(libraryType) {
		return IsAudioFile(name)
	}
	if !IsVideoFile(name) {
		return false
	}
	return !IsSample(name) && ExtraFileType(name) == ""
}

// The extra types a film or series keeps beside it, as the API names them
const (
	ExtraTrailer         = "trailer"
	ExtraFeaturette      = "featurette"
	ExtraBehindTheScenes = "behind_the_scenes"
	ExtraDeletedScene    = "deleted_scene"
	ExtraInterview       = "interview"
	ExtraScene           = "scene"
	ExtraShort           = "short"
	ExtraOther           = "other"
)

var extrasDirTypes = map[string]string{
	"trailers":          ExtraTrailer,
	"featurettes":       ExtraFeaturette,
	"behind the scenes": ExtraBehindTheScenes,
	"deleted scenes":    ExtraDeletedScene,
	"interviews":        ExtraInterview,
	"scenes":            ExtraScene,
	"shorts":            ExtraShort,
	"extras":            ExtraOther,
	"other":             ExtraOther,
}

// People also keep whole films in folders with these names, so they hold extras only inside a title's own folder
var ambiguousExtrasDirs = map[string]bool{"scenes": true, "shorts": true, "other": true}

// Trailers keep the three separators the older naming allowed, every other kind takes the dash alone
var extraSuffixes = []struct{ suffix, kind string }{
	{"-trailer", ExtraTrailer}, {".trailer", ExtraTrailer}, {"_trailer", ExtraTrailer},
	{"-featurette", ExtraFeaturette},
	{"-behindthescenes", ExtraBehindTheScenes},
	{"-deleted", ExtraDeletedScene},
	{"-interview", ExtraInterview},
	{"-scene", ExtraScene},
	{"-short", ExtraShort},
	{"-other", ExtraOther},
}

func folderKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Empty for a folder that holds no extras
func ExtrasDirType(name string) string {
	return extrasDirTypes[folderKey(name)]
}

func IsAmbiguousExtrasDir(name string) bool {
	return ambiguousExtrasDirs[folderKey(name)]
}

func IsSampleDir(name string) bool {
	return folderKey(name) == "samples"
}

// Folders a scan never enters. The caller decides about the ambiguous extras names
func IsExtrasDir(name string) bool {
	key := folderKey(name)
	return IsSampleDir(name) || (extrasDirTypes[key] != "" && !ambiguousExtrasDirs[key])
}

func fileStem(name string) string {
	return strings.TrimSpace(strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name))))
}

var codecTagRe = regexp.MustCompile(`(?i)[\s._-]+(?:hevc|avc|av1|[xh]\.?26[45])$`)

// Conversion tools append the codec to the name they were given, behind whatever the name ends with
func TrimCodecTag(stem string) string {
	return codecTagRe.ReplaceAllString(stem, "")
}

func IsSample(name string) bool {
	stem := TrimCodecTag(fileStem(name))
	if stem == "sample" {
		return true
	}
	for _, suffix := range []string{"-sample", ".sample", "_sample"} {
		if strings.HasSuffix(stem, suffix) {
			return true
		}
	}
	return false
}

// Episode titles such as "S02E05 - Crime-Scene" end like an extra, so only a trailer suffix outranks the episode number
var episodeMarkerRe = regexp.MustCompile(`(?i)\bs\d{1,4}\s*e\d{1,4}|\b\d{1,2}x\d{2,3}\b`)

// The extra type a video file's name declares, by its suffix or as a bare "trailer", and empty for every other file
func ExtraFileType(name string) string {
	stem := fileStem(name)
	if stem == "trailer" {
		return ExtraTrailer
	}
	for _, extra := range extraSuffixes {
		if !strings.HasSuffix(stem, extra.suffix) || len(stem) == len(extra.suffix) {
			continue
		}
		if extra.kind != ExtraTrailer && episodeMarkerRe.MatchString(stem) {
			return ""
		}
		return extra.kind
	}
	return ""
}

// The file's stem without its extra suffix in its own case, and empty for a bare "trailer" or a file that is no extra
func TrimExtraSuffix(name string) string {
	stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	lower := strings.ToLower(stem)
	for _, extra := range extraSuffixes {
		if strings.HasSuffix(lower, extra.suffix) {
			return strings.TrimSpace(stem[:len(stem)-len(extra.suffix)])
		}
	}
	return ""
}

// The lower-cased stem a loose extra names its film by
func ExtraOwnerStem(name string) string {
	return strings.ToLower(TrimExtraSuffix(name))
}

func InExtrasDir(relPath string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(filepath.Dir(relPath)), "/"), IsExtrasDir)
}

func IsIgnoredDir(name string) bool {
	if name == "" {
		return true
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@") {
		return true
	}
	// Preview folders another media server keeps beside each video hold thousands of images and no media
	return strings.HasSuffix(strings.ToLower(name), ".trickplay")
}

func IsSubtitleFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".srt", ".vtt", ".ass", ".ssa":
		return true
	default:
		return false
	}
}
