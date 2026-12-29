// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Where trailers and extras attach, and that none of them becomes a title, an episode or a season

package scanner

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/getmatinee/matinee-server/internal/transcode"
)

type keptExtra struct {
	media, kind, title, path string
}

func extrasOf(t *testing.T, r *Scanner) []keptExtra {
	t.Helper()
	rows, err := r.deps.DB.Query(`
		SELECT m.title, x.extra_type, x.title, x.file_path FROM media_extras x JOIN media m ON m.id = x.media_id ORDER BY x.file_path`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []keptExtra
	for rows.Next() {
		var e keptExtra
		if err := rows.Scan(&e.media, &e.kind, &e.title, &e.path); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func titlesOf(t *testing.T, r *Scanner) []string {
	t.Helper()
	rows, err := r.deps.DB.Query(`SELECT title FROM media ORDER BY title`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			t.Fatal(err)
		}
		out = append(out, title)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFilmExtrasAttachToTheirFilm(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newLookupsOffScanner(t, "movie", "movies")
	for _, rel := range []string{
		"movies/Heist (2010)/Heist (2010).mkv",
		"movies/Heist (2010)/Heist (2010)-trailer.mkv",
		"movies/Heist (2010)/Heist (2010)-sample.mkv",
		"movies/Heist (2010)/Featurettes/Making of.mkv",
		"movies/Heist (2010)/Shorts/The vault.mkv",
		"movies/Heist (2010)/Interviews/Director-interview.mkv",
		"movies/Flat/Alpha (2001).mkv",
		"movies/Flat/Alpha (2001)-trailer.mkv",
		"movies/Flat/Beta (2002).mkv",
		"movies/Flat/Trailers/Unclaimed.mkv",
		"movies/Shorts/Tiny.mkv",
		"movies/Shorts/Small.mkv",
	} {
		writeDistinct(t, root, rel)
	}
	runScan(t, r, library)

	if got, want := titlesOf(t, r), []string{"Alpha (2001)", "Beta (2002)", "Heist (2010)", "Small", "Tiny"}; !slices.Equal(got, want) {
		t.Errorf("titles = %q, want %q, so no extra or sample became a title and a Shorts folder at the root still holds films", got, want)
	}
	want := []keptExtra{
		{"Alpha (2001)", "trailer", "", "movies/Flat/Alpha (2001)-trailer.mkv"},
		{"Heist (2010)", "featurette", "Making of", "movies/Heist (2010)/Featurettes/Making of.mkv"},
		{"Heist (2010)", "trailer", "", "movies/Heist (2010)/Heist (2010)-trailer.mkv"},
		{"Heist (2010)", "interview", "Director", "movies/Heist (2010)/Interviews/Director-interview.mkv"},
		{"Heist (2010)", "short", "The vault", "movies/Heist (2010)/Shorts/The vault.mkv"},
	}
	if got := extrasOf(t, r); !slices.Equal(got, want) {
		t.Errorf("extras = %+v\nwant %+v", got, want)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE file_path LIKE '%trailer%' OR file_path LIKE '%Featurettes%'`); n != 0 {
		t.Errorf("%d extras were indexed as media files", n)
	}

	if err := os.Remove(filepath.Join(root, "movies/Heist (2010)/Heist (2010)-trailer.mkv")); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_extras WHERE file_path = $1`, "movies/Heist (2010)/Heist (2010)-trailer.mkv"); n != 0 {
		t.Error("a deleted trailer is still listed")
	}
}

func TestSeriesExtrasNeverBecomeEpisodesOrSeasons(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	for _, rel := range []string{
		"tv/Show/Season 1/Show - S01E01.mkv",
		"tv/Show/Season 1/Show - S01E02.mkv",
		"tv/Show/Season 1/Deleted Scenes/Cut.mkv",
		"tv/Show/Featurettes/Cast.mkv",
		"tv/Show/Other/Bloopers.mkv",
		"tv/Show/Show-trailer.mkv",
	} {
		writeDistinct(t, root, rel)
	}
	runScan(t, r, library)

	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episodes`); n != 2 {
		t.Errorf("%d episodes, want the two real ones", n)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_seasons`); n != 1 {
		t.Errorf("%d seasons, want only season 1, an extras folder is no season", n)
	}
	kinds := map[string]string{}
	for _, extra := range extrasOf(t, r) {
		if extra.media != "Show" {
			t.Errorf("%s belongs to %q", extra.path, extra.media)
		}
		kinds[filepath.Base(extra.path)] = extra.kind
	}
	want := map[string]string{"Cut.mkv": "deleted_scene", "Cast.mkv": "featurette", "Bloopers.mkv": "other", "Show-trailer.mkv": "trailer"}
	if len(kinds) != len(want) {
		t.Errorf("extras = %v, want %v", kinds, want)
	}
	for name, kind := range want {
		if kinds[name] != kind {
			t.Errorf("%s is %q, want %q", name, kinds[name], kind)
		}
	}
}

// An index made before extras existed holds a featurette as a film, which the next scan turns into an extra
func TestAnOlderIndexOfAnExtraIsMovedToItsFilm(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newLookupsOffScanner(t, "movie", "movies")
	allowRemoval(r)
	writeDistinct(t, root, "movies/Heist (2010)/Heist (2010).mkv")
	writeDistinct(t, root, "movies/Heist (2010)/Shorts/The vault.mkv")
	writeDistinct(t, root, "movies/Heist (2010)/Heist (2010)-featurette.mkv")
	insertMedia(t, r, library, "The vault", "movie", "movies/Heist (2010)/Shorts/The vault.mkv")
	insertMedia(t, r, library, "Heist featurette", "movie", "movies/Heist (2010)/Heist (2010)-featurette.mkv")
	runScan(t, r, library)

	if got := titlesOf(t, r); !slices.Equal(got, []string{"Heist (2010)"}) {
		t.Errorf("titles = %q, want only the film", got)
	}
	if n := len(extrasOf(t, r)); n != 2 {
		t.Errorf("%d extras, want the short and the featurette", n)
	}
}

func TestSingleTitleFolder(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  bool
	}{
		{"one film", []string{"Film.mkv"}, true},
		{"one stacked film", []string{"Film - part1.mkv", "Film - part2.mkv"}, true},
		{"two films", []string{"Alpha.mkv", "Beta.mkv"}, false},
		{"no film", nil, false},
		{"only extras", []string{"Film-trailer.mkv"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.files {
				touch(t, dir, name)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := singleTitleFolder("movie", dir, entries); got != tc.want {
				t.Errorf("singleTitleFolder = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAnExtraTakesItsStillWhenItGoes(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newLookupsOffScanner(t, "movie", "movies")
	r.deps.Config.MetadataCachePath = t.TempDir()
	writeDistinct(t, root, "movies/Heist (2010)/Heist (2010).mkv")
	writeDistinct(t, root, "movies/Heist (2010)/Heist (2010)-trailer.mkv")
	runScan(t, r, library)
	var id string
	if err := r.deps.DB.QueryRow(`SELECT CAST(id AS TEXT) FROM media_extras`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	still := transcode.ExtraStillPath(r.deps.Config.MetadataCachePath, id)
	if err := os.MkdirAll(filepath.Dir(still), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(still, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "movies/Heist (2010)/Heist (2010)-trailer.mkv")); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if _, err := os.Stat(still); err == nil {
		t.Error("the still of a removed extra is still on disk")
	}
}

// Scans render the still of a new extra, and the next scan replaces a still that went missing
func TestTheScanRendersExtraStills(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG to render real stills")
	}
	r, library, root := newLookupsOffScanner(t, "movie", "movies")
	r.deps.Config.MetadataCachePath = t.TempDir()
	writeDistinct(t, root, "movies/Heist (2010)/Heist (2010).mkv")
	trailer := filepath.Join(root, "movies/Heist (2010)/Heist (2010)-trailer.mkv")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=10:duration=4",
		"-c:v", "libx264", "-preset", "ultrafast", trailer).CombinedOutput(); err != nil {
		t.Fatalf("make trailer: %v %s", err, out)
	}
	runScan(t, r, library)
	var id string
	if err := r.deps.DB.QueryRow(`SELECT CAST(id AS TEXT) FROM media_extras`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	still := transcode.ExtraStillPath(r.deps.Config.MetadataCachePath, id)
	if _, err := os.Stat(still); err != nil {
		t.Fatalf("the scan rendered no still: %v", err)
	}
	if err := os.Remove(still); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if _, err := os.Stat(still); err != nil {
		t.Errorf("the next scan did not replace the missing still: %v", err)
	}
}
