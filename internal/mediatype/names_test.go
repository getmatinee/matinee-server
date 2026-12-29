// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The names a scan indexes, and the junk files and folders it passes over

package mediatype

import "testing"

func TestExtrasFolders(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		pruned    bool
		ambiguous bool
	}{
		{"Extras", ExtraOther, true, false},
		{"extras", ExtraOther, true, false},
		{"Trailers", ExtraTrailer, true, false},
		{"Featurettes", ExtraFeaturette, true, false},
		{"Behind The Scenes", ExtraBehindTheScenes, true, false},
		{"Deleted Scenes", ExtraDeletedScene, true, false},
		{"Interviews", ExtraInterview, true, false},
		{"Scenes", ExtraScene, false, true},
		{"Shorts", ExtraShort, false, true},
		{"Other", ExtraOther, false, true},
		{"Samples", "", true, false},
		{"Season 01", "", false, false},
		{"Extra Credits", "", false, false},
		{"Movie (2020)", "", false, false},
	}
	for _, c := range cases {
		if got := ExtrasDirType(c.name); got != c.kind {
			t.Errorf("ExtrasDirType(%q) = %q, want %q", c.name, got, c.kind)
		}
		if got := IsExtrasDir(c.name); got != c.pruned {
			t.Errorf("IsExtrasDir(%q) = %v, want %v", c.name, got, c.pruned)
		}
		if got := IsAmbiguousExtrasDir(c.name); got != c.ambiguous {
			t.Errorf("IsAmbiguousExtrasDir(%q) = %v, want %v", c.name, got, c.ambiguous)
		}
	}
}

func TestExtraAndSampleFiles(t *testing.T) {
	cases := []struct {
		name   string
		sample bool
		kind   string
		owner  string
	}{
		{"sample.mkv", true, "", ""},
		{"Sample.mp4", true, "", ""},
		{"Movie (2020)-sample.mkv", true, "", ""},
		{"Movie.2020.sample.mkv", true, "", ""},
		{"show.s07e02.720p.proper.sample-HEVC.mkv", true, "", ""},
		{"Movie - Free Sample Day-HEVC.mkv", false, "", ""},
		{"trailer.mkv", false, ExtraTrailer, ""},
		{"Movie_2020_trailer.mp4", false, ExtraTrailer, "movie_2020"},
		{"Movie (2020)-trailer.mkv", false, ExtraTrailer, "movie (2020)"},
		{"Movie (2020).trailer.mkv", false, ExtraTrailer, "movie (2020)"},
		{"Movie (2020)-featurette.mkv", false, ExtraFeaturette, "movie (2020)"},
		{"Movie (2020)-behindthescenes.mp4", false, ExtraBehindTheScenes, "movie (2020)"},
		{"Movie (2020)-deleted.mkv", false, ExtraDeletedScene, "movie (2020)"},
		{"Movie (2020)-interview.mkv", false, ExtraInterview, "movie (2020)"},
		{"Movie (2020)-scene.mkv", false, ExtraScene, "movie (2020)"},
		{"Movie (2020)-short.mkv", false, ExtraShort, "movie (2020)"},
		{"Movie (2020)-other.mkv", false, ExtraOther, "movie (2020)"},
		{"Movie (2020).featurette.mkv", false, "", ""},
		{"Show - S02E05 - Crime-Scene.mkv", false, "", ""},
		{"Show - 2x05 - Each-Other.mkv", false, "", ""},
		{"Show - S01E01-trailer.mkv", false, ExtraTrailer, "show - s01e01"},
		{"Movie (2020).mkv", false, "", ""},
		{"Trailer Park Boys - S01E01.mkv", false, "", ""},
		{"Free Samples (2012).mkv", false, "", ""},
		{"sampler.mkv", false, "", ""},
		{"The Other (1972).mkv", false, "", ""},
	}
	for _, c := range cases {
		if got := IsSample(c.name); got != c.sample {
			t.Errorf("IsSample(%q) = %v, want %v", c.name, got, c.sample)
		}
		if got := ExtraFileType(c.name); got != c.kind {
			t.Errorf("ExtraFileType(%q) = %q, want %q", c.name, got, c.kind)
		}
		if c.kind != "" {
			if got := ExtraOwnerStem(c.name); got != c.owner {
				t.Errorf("ExtraOwnerStem(%q) = %q, want %q", c.name, got, c.owner)
			}
		}
	}
}

func TestShouldIndexSkipsJunk(t *testing.T) {
	if ShouldIndex("movie", "/media/Movies/Movie (2020)/sample.mkv") {
		t.Error("sample.mkv should not be indexed in a movie library")
	}
	if !ShouldIndex("movie", "/media/Movies/Movie (2020)/Movie (2020).mkv") {
		t.Error("regular movie file should be indexed")
	}
	if ShouldIndex("tv", "/media/TV/Show/Season 01/Show - S01E01-trailer.mkv") {
		t.Error("trailer file should not be indexed in a tv library")
	}
	if ShouldIndex("movie", "/media/Movies/Movie (2020)/Movie (2020)-featurette.mkv") {
		t.Error("an extra must never be indexed as a title of its own")
	}
	if !ShouldIndex("music", "/media/Music/Samples/kick.wav") {
		t.Error("music files are not affected by the sample filter")
	}
}

func TestVideoExtensionsCoverDiscRips(t *testing.T) {
	for _, name := range []string{"00001.m2ts", "clip.mts", "film.mpeg", "VTS_01_1.vob", "Film.3gp", "Film.ogv"} {
		if !ShouldIndex("movie", "/media/Movies/Film (2001)/"+name) {
			t.Errorf("%s should be indexed in a movie library", name)
		}
	}
	for _, name := range []string{"cover.jpg", "film.nfo", "film.srt", "film.iso"} {
		if ShouldIndex("movie", "/media/Movies/Film (2001)/"+name) {
			t.Errorf("%s must not be indexed as video", name)
		}
	}
}

func TestPathContainsExtrasDir(t *testing.T) {
	if !InExtrasDir("Movies/Inception (2010)/Extras/interview.mkv") {
		t.Error("path under Extras should match")
	}
	if InExtrasDir("Movies/Inception (2010)/Inception (2010).mkv") {
		t.Error("regular path should not match")
	}
}

func TestPreviewDirectoriesAreExcludedFromMediaScans(t *testing.T) {
	for _, name := range []string{"Movie.trickplay", "Movie.TRICKPLAY"} {
		if !IsIgnoredDir(name) {
			t.Errorf("preview directory %q is scanned", name)
		}
	}
	for _, name := range []string{"Trickplay (2026)", "Season 01", "Movie.trickplay.mkv", "Matinee previews"} {
		if IsIgnoredDir(name) {
			t.Errorf("ordinary media entry %q is excluded", name)
		}
	}
}

func TestHiddenFilesAreNeverMedia(t *testing.T) {
	cases := []struct {
		libraryType string
		path        string
		want        bool
	}{
		{"tv", "/media/TV/Show/Season 01/._Show - S01E05.mkv", false},
		{"tv", "/media/TV/Show/Season 01/Show - S01E05.mkv", true},
		{"movie", "/media/Movies/Film (2001)/.Film (2001).mkv", false},
		{"movie", "/media/Movies/Film (2001)/.mkv", false},
		{"music", "/media/Music/Artist/Album/._01 - Song.flac", false},
		{"music", "/media/Music/Artist/Album/01 - Song.flac", true},
		{"audiobooks", "/media/Books/Author/Book/._Chapter 1.m4b", false},
	}
	for _, c := range cases {
		if got := ShouldIndex(c.libraryType, c.path); got != c.want {
			t.Errorf("ShouldIndex(%q, %q) = %v, want %v", c.libraryType, c.path, got, c.want)
		}
	}
}

func TestSubtitleFilesAreRecognized(t *testing.T) {
	for name, want := range map[string]bool{
		"Film.en.srt": true, "Film.VTT": true, "Film.ass": true, "Film.ssa": true,
		"Film.sub": false, "Film.idx": false, "Film.nfo": false, "Film.mkv": false,
	} {
		if got := IsSubtitleFile(name); got != want {
			t.Errorf("IsSubtitleFile(%q) = %v, want %v", name, got, want)
		}
	}
}
