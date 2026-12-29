// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The type predicates, SQL literals and slices must agree, since every package splices them into its queries

package mediatype

import (
	"fmt"
	"strings"
	"testing"
)

func TestEveryTypeHasExactlyOneShape(t *testing.T) {
	for _, typ := range AllTypes() {
		shapes := 0
		for _, is := range []bool{IsFilm(typ), IsSeries(typ), IsAlbum(typ)} {
			if is {
				shapes++
			}
		}
		if shapes != 1 {
			t.Errorf("%s matches %d shapes, want exactly one", typ, shapes)
		}
	}
	if IsFilm("tv") || IsSeries("movie") || IsAlbum("documentary") || IsAudiobook("music") || IsMusic("audiobook") {
		t.Error("a predicate accepted a type of another shape")
	}
	if !IsSeries("Documentary_Series") || !IsFilm("MOVIE") {
		t.Error("the predicates are case-insensitive")
	}
}

func TestSQLLiteralsMatchTheSlices(t *testing.T) {
	literal := func(types []string) string {
		quoted := make([]string, len(types))
		for i, typ := range types {
			quoted[i] = fmt.Sprintf("'%s'", typ)
		}
		return "(" + strings.Join(quoted, ", ") + ")"
	}
	if got := literal(AllTypes()); got != AllSQL {
		t.Errorf("AllSQL = %s, AllTypes() spells %s", AllSQL, got)
	}
	if got := literal(SeriesTypes()); got != SeriesSQL {
		t.Errorf("SeriesSQL = %s, SeriesTypes() spells %s", SeriesSQL, got)
	}
	if got := literal(FilmTypes()); got != FilmSQL {
		t.Errorf("FilmSQL = %s, FilmTypes() spells %s", FilmSQL, got)
	}
	var documentaries []string
	for _, typ := range AllTypes() {
		if strings.HasPrefix(typ, "documentary") {
			documentaries = append(documentaries, typ)
		}
	}
	if got := literal(documentaries); got != DocumentarySQL {
		t.Errorf("DocumentarySQL = %s, the documentary types spell %s", DocumentarySQL, got)
	}
	var films, audio, visual []string
	for _, typ := range AllTypes() {
		if IsFilm(typ) {
			films = append(films, typ)
		}
		if IsAlbum(typ) {
			audio = append(audio, typ)
		}
		if !IsAlbum(typ) {
			visual = append(visual, typ)
		}
	}
	if got := literal(films); got != FilmSQL {
		t.Errorf("FilmSQL = %s, the film predicates spell %s", FilmSQL, got)
	}
	if got := literal(audio); got != AudioSQL {
		t.Errorf("AudioSQL = %s, the album predicates spell %s", AudioSQL, got)
	}
	if got := literal(visual); got != VisualSQL {
		t.Errorf("VisualSQL = %s, the non-album types spell %s", VisualSQL, got)
	}
}

func TestAudioLibraryTypes(t *testing.T) {
	for libraryType, want := range map[string]bool{"music": true, "audiobooks": true, "movie": false, "tv": false, "documentary": false, "other": false} {
		if got := IsAudioLibrary(libraryType); got != want {
			t.Errorf("IsAudioLibrary(%q) = %v, want %v", libraryType, got, want)
		}
	}
}

// The tuple form is the same expression in parentheses, so a comparison against it orders identically
func TestPartOrder(t *testing.T) {
	want := "COALESCE(mf.disc_number, 1), COALESCE(mf.track_number, 9999), mf.file_path"
	if got := PartOrderBy("mf"); got != want {
		t.Errorf("PartOrderBy = %q, want %q", got, want)
	}
	if got := PartOrderTuple("mf"); got != "("+want+")" {
		t.Errorf("PartOrderTuple = %q, want the same expression in parentheses", got)
	}
}

func TestAudioFileExtensions(t *testing.T) {
	for _, path := range []string{"a.mp3", "a.FLAC", "a.aac", "a.wav", "a.m4a", "a.m4b", "a.ogg", "a.opus"} {
		if !IsAudioFile(path) {
			t.Errorf("%s is indexed audio", path)
		}
	}
	for _, path := range []string{"a.mkv", "a.mp4", "a.wma", "a.aiff", "a.ape", "noext"} {
		if IsAudioFile(path) {
			t.Errorf("%s must not count as indexed audio", path)
		}
	}
}
