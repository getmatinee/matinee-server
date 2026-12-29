// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for which file holds an episode, so two files of one episode settle instead of trading the episode every scan

package scanner

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
)

func writeSized(t *testing.T, root, rel string, size int) {
	t.Helper()
	touch(t, root, rel)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(strings.Repeat("x", size)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func episodeFile(t *testing.T, r *Scanner, episode int) string {
	t.Helper()
	var path string
	if err := r.deps.DB.QueryRow(`SELECT file_path FROM tv_episodes WHERE episode_number = $1`, episode).Scan(&path); err != nil {
		t.Fatalf("episode %d: %v", episode, err)
	}
	return path
}

func TestTheLargerOfTwoFilesThatArrivedTogetherKeepsTheEpisode(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const small, large = "tv/Show/Season 1/Show - S01E01 720p.mkv", "tv/Show/Season 1/Show - S01E01 1080p.mkv"
	writeSized(t, root, small, 10)
	writeSized(t, root, large, 20)
	for scan := 1; scan <= 3; scan++ {
		runScan(t, r, library)
		if got := episodeFile(t, r, 1); got != large {
			t.Fatalf("after scan %d the episode plays %q, want the larger file", scan, got)
		}
	}
}

func TestTakesEpisodeSlot(t *testing.T) {
	now := time.Now()
	const named, unnamed = "Show - S01E01 a.mkv", "Show - S01E09.mkv"
	for _, tc := range []struct {
		name         string
		file, holder slotFile
		want         bool
	}{
		{"a smaller file added later wins", slotFile{named, 10, now}, slotFile{named, 20, now.Add(-time.Hour)}, true},
		{"a larger file that was there before stays unused", slotFile{named, 20, now.Add(-time.Hour)}, slotFile{named, 10, now}, false},
		{"files that arrived together go by size", slotFile{named, 20, now}, slotFile{named, 10, now.Add(-time.Minute)}, true},
		{"the smaller of two that arrived together loses", slotFile{named, 10, now}, slotFile{named, 20, now.Add(-time.Minute)}, false},
		{"the holder keeps a tie", slotFile{named, 10, now}, slotFile{named, 10, now}, false},
		{"a name that states the episode beats a later file", slotFile{named, 10, now.Add(-time.Hour)}, slotFile{unnamed, 20, now}, true},
		{"a later file without the name does not win", slotFile{unnamed, 20, now}, slotFile{named, 10, now.Add(-time.Hour)}, false},
		{"rows without a date go by size", slotFile{named, 20, time.Time{}}, slotFile{named, 10, now}, true},
	} {
		if got := takesEpisodeSlot(tc.file, tc.holder, 1); got != tc.want {
			t.Errorf("%s: takes the episode = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// NFO numbers that land on an episode another file is named for describe that file, which a sidecar written during an earlier flip does
func TestAnNFONumberThatClashesFallsBackToTheFilename(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	writeDistinct(t, root, "tv/Show/Season 1/Show - S01E01 - First.mkv")
	writeDistinct(t, root, "tv/Show/Season 1/Show - S01E27 - Later.mkv")
	nfo := filepath.Join(root, "tv/Show/Season 1/Show - S01E27 - Later.nfo")
	if err := os.WriteFile(nfo, []byte("<episodedetails><title>Wrong Title</title><episode>1</episode></episodedetails>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for scan := 1; scan <= 3; scan++ {
		runScan(t, r, library)
		if got := episodeFile(t, r, 1); got != "tv/Show/Season 1/Show - S01E01 - First.mkv" {
			t.Fatalf("after scan %d episode 1 plays %q", scan, got)
		}
		if got := episodeFile(t, r, 27); got != "tv/Show/Season 1/Show - S01E27 - Later.mkv" {
			t.Fatalf("after scan %d episode 27 plays %q", scan, got)
		}
	}
	var title string
	if err := r.deps.DB.QueryRow(`SELECT COALESCE(title, '') FROM tv_episodes WHERE episode_number = 27`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title == "Wrong Title" {
		t.Error("episode 27 took the title of the NFO that described another episode")
	}
}

func writeEpisodeNFO(t *testing.T, root, name string, episode int, title string) {
	t.Helper()
	body := fmt.Sprintf("<episodedetails><title>%s</title><season>1</season><episode>%d</episode></episodedetails>", title, episode)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(seasonFolder+name+".nfo")), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Ten episodes of a series were one episode 1080, because every sidecar held the resolution as its number
func TestSidecarsThatContradictEachOtherLeaveTheEpisodesToTheFilenames(t *testing.T) {
	files := []string{"Show - S01E01 - One", "Show - S01E02 - Two", "Show - S01E03 - Three"}
	for name, c := range map[string]struct {
		stated  []int
		earlier []int
		settled map[int]int
	}{
		"all at once":                             {[]int{1080, 1080, 1080}, nil, nil},
		"after one of them was filed by number":   {[]int{1080, 1080, 1080}, []int{2}, map[int]int{1080: 2}},
		"after two of them had swapped places":    {[]int{2, 1, 1}, []int{0, 1}, map[int]int{2: 0, 1: 1}},
		"a sidecar on the episode of another one": {[]int{1, 1, 3}, []int{0}, map[int]int{1: 0}},
	} {
		t.Run(name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			write := func(i int) {
				writeSized(t, root, seasonFolder+files[i]+".mkv", 10+i)
				writeEpisodeNFO(t, root, files[i], c.stated[i], fmt.Sprintf("stated %d", c.stated[i]))
			}
			viewer := seedViewer(t, r)
			for _, i := range c.earlier {
				write(i)
			}
			if len(c.earlier) > 0 {
				runScan(t, r, library)
			}
			for episode, i := range c.settled {
				path := seasonFolder + files[i] + ".mkv"
				if got := episodeFile(t, r, episode); got != path {
					t.Fatalf("before the others came episode %d plays %q, want %q", episode, got, path)
				}
				seedProgress(t, r, viewer, fileIDOfPath(t, r, path), seriesMediaOf(t, r, path), "tv_series", float64(100+i))
			}
			ageFiles(t, r)
			for i := range files {
				if !slices.Contains(c.earlier, i) {
					write(i)
				}
			}
			for scan := 1; scan <= 3; scan++ {
				result := runScan(t, r, library)
				if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episodes`); n != len(files) {
					t.Fatalf("scan %d: %d episodes, want %d", scan, n, len(files))
				}
				for i, file := range files {
					if got := episodeFile(t, r, i+1); got != seasonFolder+file+".mkv" {
						t.Fatalf("scan %d: episode %d plays %q", scan, i+1, got)
					}
				}
				want := models.ScanResult{}
				if scan == 1 {
					want.Added = len(files) - len(c.earlier)
				}
				if result != want {
					t.Errorf("scan %d reports %+v, want %+v", scan, result, want)
				}
			}
			var title string
			if err := r.deps.DB.QueryRow(`SELECT title FROM tv_episodes WHERE episode_number = 2`).Scan(&title); err != nil {
				t.Fatal(err)
			}
			if title != "Two" {
				t.Errorf("episode 2 is called %q, want the title in its filename", title)
			}
			for _, i := range c.settled {
				if got := positionOf(t, r, fileIDOfPath(t, r, seasonFolder+files[i]+".mkv")); got != float64(100+i) {
					t.Errorf("%s resumes at %v, want the position it was left at", files[i], got)
				}
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM replaced_files`); n != 0 {
				t.Errorf("%d files count as replaced by another episode", n)
			}
		})
	}
}

// Sidecars that renumber a season without a clash are how a library keeps another order than its filenames
func TestSidecarsThatAgreeStillRenumberTheirFiles(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	for i, stated := range []int{3, 1, 2} {
		name := fmt.Sprintf("Show - S01E%02d", i+1)
		writeDistinct(t, root, seasonFolder+name+".mkv")
		writeEpisodeNFO(t, root, name, stated, "Title")
	}
	for scan := 1; scan <= 2; scan++ {
		runScan(t, r, library)
		if got := episodeFile(t, r, 3); got != seasonFolder+"Show - S01E01.mkv" {
			t.Fatalf("scan %d: episode 3 plays %q, want the file whose sidecar says so", scan, got)
		}
	}
}

// The episode NFO Matinee writes names its still in thumb, so a scan that reads only art poster loses every still when a library is added again
func TestAScanReadsTheStillAnEpisodeNFONames(t *testing.T) {
	const dir = "tv/Show/Season 1/"
	for _, tc := range []struct {
		name      string
		nfo       string
		wantStill string
	}{
		{"a still named in thumb, as Matinee writes it", "<thumb>Show - S01E01.still.jpg</thumb>", "Show - S01E01.still.jpg"},
		{"a still named in art poster", "<art><poster>Show - S01E01-thumb.jpg</poster></art>", "Show - S01E01-thumb.jpg"},
		{"art poster wins when both name a file", "<art><poster>Show - S01E01-thumb.jpg</poster></art><thumb>Show - S01E01.still.jpg</thumb>", "Show - S01E01-thumb.jpg"},
		{"thumb is used when art poster names a missing file", "<art><poster>gone.jpg</poster></art><thumb>Show - S01E01.still.jpg</thumb>", "Show - S01E01.still.jpg"},
		{"a provider address in thumb is not a file", "<thumb>https://image.example/still.jpg</thumb>", ""},
		{"a thumb that names a missing file leaves the still empty", "<thumb>gone.jpg</thumb>", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			r.deps.AssetURLFromPath = func(base, candidate string) *string {
				if candidate == "" {
					return nil
				}
				if _, err := os.Stat(filepath.Join(base, candidate)); err != nil {
					return nil
				}
				return &candidate
			}
			writeDistinct(t, root, dir+"Show - S01E01.mkv")
			touch(t, root, dir+"Show - S01E01.still.jpg")
			touch(t, root, dir+"Show - S01E01-thumb.jpg")
			nfo := "<episodedetails><title>Pilot</title><episode>1</episode>" + tc.nfo + "</episodedetails>"
			if err := os.WriteFile(filepath.Join(root, dir+"Show - S01E01.nfo"), []byte(nfo), 0o644); err != nil {
				t.Fatal(err)
			}
			runScan(t, r, library)
			var stored *string
			if err := r.deps.DB.QueryRow(`SELECT still_url FROM tv_episodes WHERE episode_number = 1`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			got := ""
			if stored != nil {
				got = *stored
			}
			if got != tc.wantStill {
				t.Errorf("still_url = %q, want %q", got, tc.wantStill)
			}
		})
	}
}

// Rescans read the NFO again once the video changed, and the thumb must then leave a still picked in the editor alone
func TestARescanFillsOnlyAMissingStillFromTheThumb(t *testing.T) {
	const dir = "tv/Show/Season 1/"
	const picked = dir + "picked.jpg"
	for _, tc := range []struct {
		name        string
		nfo         string
		pickedLives bool
		wantStill   string
	}{
		{"a live stored still outlives a thumb that names another file", "<thumb>Show - S01E01.still.jpg</thumb>", true, "/api/assets?path=" + url.QueryEscape(picked)},
		{"a stored still whose file is gone is replaced by the thumb", "<thumb>Show - S01E01.still.jpg</thumb>", false, "Show - S01E01.still.jpg"},
		{"art poster replaces a live stored still, as it names the still on purpose", "<art><poster>Show - S01E01.still.jpg</poster></art>", true, "Show - S01E01.still.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			r.deps.AssetURLFromPath = func(base, candidate string) *string {
				if candidate == "" {
					return nil
				}
				if _, err := os.Stat(filepath.Join(base, candidate)); err != nil {
					return nil
				}
				return &candidate
			}
			writeSized(t, root, dir+"Show - S01E01.mkv", 10)
			runScan(t, r, library)
			touch(t, root, dir+"Show - S01E01.still.jpg")
			if tc.pickedLives {
				touch(t, root, picked)
			}
			if _, err := r.deps.DB.Exec(`UPDATE tv_episodes SET still_url = $1`, "/api/assets?path="+url.QueryEscape(picked)); err != nil {
				t.Fatal(err)
			}
			nfo := "<episodedetails><title>Pilot</title><episode>1</episode>" + tc.nfo + "</episodedetails>"
			if err := os.WriteFile(filepath.Join(root, dir+"Show - S01E01.nfo"), []byte(nfo), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSized(t, root, dir+"Show - S01E01.mkv", 20)
			runScan(t, r, library)
			var stored *string
			if err := r.deps.DB.QueryRow(`SELECT still_url FROM tv_episodes WHERE episode_number = 1`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			got := ""
			if stored != nil {
				got = *stored
			}
			if got != tc.wantStill {
				t.Errorf("still_url = %q, want %q", got, tc.wantStill)
			}
		})
	}
}

func TestRelinkClearsADeadLocalStill(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stillOnDisk bool
		wantStill   bool
	}{
		{"a still whose file is gone is cleared for the fill", false, false},
		{"a still that exists is kept", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubFFprobe(t)
			r, library, root := newFilesystemScanner(t, "tv")
			r.deps.AssetURLFromPath = func(string, string) *string { return nil }
			media, series := seedSeries(t, r, library, "Show", "tv/Show")
			old := "tv/Show/Season 1/Show - S01E01 - 720p.mkv"
			if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, $2)`, media, old); err != nil {
				t.Fatal(err)
			}
			season := seedSeason(t, r, series, 1, old)
			still := "tv/Show/Season 1/Show - S01E01 - 720p.still.jpg"
			if tc.stillOnDisk {
				touch(t, root, still)
			}
			if _, err := r.deps.DB.Exec(`UPDATE tv_episodes SET title = 'Pilot', overview = 'Plot', still_url = $2 WHERE season_id = $1`,
				season, "/api/assets?path="+url.QueryEscape(still)); err != nil {
				t.Fatal(err)
			}
			writeDistinct(t, root, "tv/Show/Season 1/Show - S01E01 - 1080p.mkv")
			var pending []pendingEpisodeFetch
			if _, err := r.processTVSeason(t.Context(), library, "Show", series, media, 1, filepath.Join(root, "tv/Show/Season 1"), false, quietLogger(), map[string]knownMediaFile{}, &pending); err != nil {
				t.Fatal(err)
			}
			var stored *string
			if err := r.deps.DB.QueryRow(`SELECT still_url FROM tv_episodes WHERE season_id = $1`, season).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if (stored != nil) != tc.wantStill {
				t.Errorf("still_url = %v, want present %v", stored, tc.wantStill)
			}
			if !tc.wantStill && len(pending) != 1 {
				t.Errorf("queued fills = %d, want the episode queued so the fill fetches a still", len(pending))
			}
		})
	}
}

func TestARescanThatChangesNothingLeavesTheEpisodeRowAlone(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	writeDistinct(t, root, "tv/Show/Season 1/Show - S01E01 - Pilot.mkv")
	runScan(t, r, library)
	stamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := r.deps.DB.Exec(`UPDATE tv_episodes SET updated_at = $1`, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`DELETE FROM media_file_probes`); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	var updated time.Time
	if err := r.deps.DB.QueryRow(`SELECT updated_at FROM tv_episodes`).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	if !updated.Equal(stamp) {
		t.Errorf("updated_at moved to %v on a rescan that changed nothing", updated)
	}
}

func TestAKnownDocumentaryWithoutAProbeIsProbedOnce(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newLookupsOffScanner(t, "documentary", "docs")
	writeDistinct(t, root, "docs/Planet (2006)/Planet (2006).mkv")
	runScan(t, r, library)
	if _, err := r.deps.DB.Exec(`DELETE FROM media_file_probes`); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_file_probes`); n != 1 {
		t.Errorf("probe rows = %d, want the known documentary probed again", n)
	}
}

// Sidecar stills can vanish while their video stays untouched, and the unchanged fast path must not hide that from the scan
func TestARescanClearsTheDeadStillOfAnUnchangedFile(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stillOnDisk bool
		wantStill   bool
	}{
		{"a still whose sidecar is gone is cleared", false, false},
		{"a still whose sidecar is there is kept", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			writeDistinct(t, root, "tv/Show/Season 1/Show - S01E01 - Pilot.mkv")
			runScan(t, r, library)
			still := "tv/Show/Season 1/Show - S01E01 - Kapitel 01 - Old Name.still.jpg"
			if tc.stillOnDisk {
				touch(t, root, still)
			}
			if _, err := r.deps.DB.Exec(`UPDATE tv_episodes SET still_url = $1`, "/api/assets?path="+url.QueryEscape(still)); err != nil {
				t.Fatal(err)
			}
			runScan(t, r, library)
			var stored *string
			if err := r.deps.DB.QueryRow(`SELECT still_url FROM tv_episodes WHERE episode_number = 1`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if (stored != nil) != tc.wantStill {
				t.Errorf("still_url = %v, want present %v", stored, tc.wantStill)
			}
		})
	}
}
