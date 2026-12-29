// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for a series that gets better files, from the scan that finds them to the history, the old ids and the scan result

package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

const seasonFolder = "tv/Show/Season 1/"

// Files of earlier scans arrived long before the next one
func ageFiles(t *testing.T, r *Scanner) {
	t.Helper()
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET created_at = $1`, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func successorOf(t *testing.T, r *Scanner, old uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT media_file_id FROM replaced_files WHERE old_file_id = $1`, old).Scan(&id); err != nil {
		t.Fatalf("successor of %s: %v", old, err)
	}
	return id
}

func seriesMediaOf(t *testing.T, r *Scanner, path string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT media_id FROM media_files WHERE file_path = $1`, path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The ffprobe stub refuses every file whose name says so, with the words ffprobe uses for damaged content
func stubPickyFFprobe(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := fmt.Sprintf(`#!/bin/sh
for last; do :; done
echo "$last" >> %q
case "$last" in *broken*) echo "$last: Invalid data found when processing input" >&2; exit 1;; esac
printf '%%s' '{"format":{"duration":"%d"},"streams":[]}'
`, calls, stubbedDuration)
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return calls
}

func TestAFileAddedLaterTakesTheEpisodeWhileTheOldOneIsStillThere(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const old, next = seasonFolder + "Show - S01E01 1080p HEVC.mkv", seasonFolder + "Show - S01E01 2160p AV1.mkv"
	writeSized(t, root, old, 40)
	runScan(t, r, library)
	ageFiles(t, r)
	viewer, oldFile := seedViewer(t, r), fileIDOfPath(t, r, old)
	seedProgress(t, r, viewer, oldFile, seriesMediaOf(t, r, old), "tv_series", 615)

	writeSized(t, root, next, 20)
	if got, want := runScan(t, r, library), (models.ScanResult{Replaced: 1, Problems: models.FileProblemCounts{Duplicates: 1}}); got != want {
		t.Errorf("scan result = %+v, want %+v", got, want)
	}
	if got := episodeFile(t, r, 1); got != next {
		t.Fatalf("the episode plays %q, want the file added later", got)
	}
	newFile := fileIDOfPath(t, r, next)
	if got := positionOf(t, r, newFile); got != 615 {
		t.Errorf("position on the new file = %v, want 615", got)
	}
	if got := successorOf(t, r, oldFile); got != newFile {
		t.Errorf("the old id leads to %s, want the new file", got)
	}
	if got, want := runScan(t, r, library), (models.ScanResult{Problems: models.FileProblemCounts{Duplicates: 1}}); got != want {
		t.Errorf("a scan without changes reports %+v, want %+v", got, want)
	}
	if got := episodeFile(t, r, 1); got != next {
		t.Errorf("the next scan gave the episode back to %q", got)
	}
}

func TestADeletedReplacementGivesTheEpisodeBack(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const old, next = seasonFolder + "Show - S01E01 old.mkv", seasonFolder + "Show - S01E01 new.mkv"
	writeDistinct(t, root, old)
	runScan(t, r, library)
	ageFiles(t, r)
	writeDistinct(t, root, next)
	runScan(t, r, library)
	oldFile, newFile := fileIDOfPath(t, r, old), fileIDOfPath(t, r, next)
	if err := os.Remove(filepath.Join(root, next)); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if got := episodeFile(t, r, 1); got != old {
		t.Fatalf("the episode plays %q, want the file that is left", got)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM replaced_files WHERE old_file_id = $1`, oldFile); n != 0 {
		t.Error("the file that plays again still leads to another one")
	}
	if got := successorOf(t, r, newFile); got != oldFile {
		t.Errorf("the deleted file leads to %s, want the one that plays", got)
	}
}

func TestAReplacementRenamedToAnotherEpisodeNoLongerAnswersForTheFirst(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const old, next, renamed = seasonFolder + "Show - S01E01 old.mkv", seasonFolder + "Show - S01E01 new.mkv", seasonFolder + "Show - S01E02 new.mkv"
	writeSized(t, root, old, 10)
	runScan(t, r, library)
	ageFiles(t, r)
	writeSized(t, root, next, 20)
	runScan(t, r, library)
	oldFile, nextFile := fileIDOfPath(t, r, old), fileIDOfPath(t, r, next)
	if got := successorOf(t, r, oldFile); got != nextFile {
		t.Fatalf("the old id leads to %s, want the replacement", got)
	}
	if err := os.Rename(filepath.Join(root, next), filepath.Join(root, renamed)); err != nil {
		t.Fatal(err)
	}
	if got, want := runScan(t, r, library), (models.ScanResult{}); got != want {
		t.Errorf("a renamed file is reported as %+v, want nothing new", got)
	}
	if one, two := episodeFile(t, r, 1), episodeFile(t, r, 2); one != old || two != renamed {
		t.Fatalf("episode 1 plays %q and episode 2 plays %q", one, two)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM replaced_files WHERE old_file_id = $1`, oldFile); n != 0 {
		t.Error("the file of episode 1 still leads to the file of episode 2")
	}
}

func TestOnlyANewFileMakesAnEpisodeThatArrivedToday(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const misnamed, corrected = seasonFolder + "Show - S01E07.mkv", seasonFolder + "Show - S01E02.mkv"
	writeSized(t, root, seasonFolder+"Show - S01E01 old.mkv", 10)
	writeSized(t, root, misnamed, 30)
	runScan(t, r, library)
	arrived := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, table := range []string{"media_files", "tv_episodes"} {
		if _, err := r.deps.DB.Exec(`UPDATE `+table+` SET created_at = $1`, arrived); err != nil {
			t.Fatal(err)
		}
	}
	writeSized(t, root, seasonFolder+"Show - S01E01 better.mkv", 20)
	writeSized(t, root, seasonFolder+"Show - S01E03.mkv", 40)
	if err := os.Rename(filepath.Join(root, misnamed), filepath.Join(root, corrected)); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if got := episodeFile(t, r, 1); got != seasonFolder+"Show - S01E01 better.mkv" {
		t.Fatalf("episode 1 plays %q, want the better file", got)
	}
	for _, tc := range []struct {
		name    string
		episode int
		today   bool
	}{{"a better file", 1, false}, {"a corrected name", 2, false}, {"a new episode", 3, true}} {
		var added time.Time
		if err := r.deps.DB.QueryRow(`SELECT created_at FROM tv_episodes WHERE episode_number = $1`, tc.episode).Scan(&added); err != nil {
			t.Fatal(err)
		}
		if today := !added.Equal(arrived); today != tc.today {
			t.Errorf("%s dates the episode %v", tc.name, added)
		}
	}
}

func TestAFileReplacedTwiceLeadsToTheLastOne(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	var ids []uuid.UUID
	for i := 1; i <= 3; i++ {
		path := fmt.Sprintf("%sShow - S01E01 v%d.mkv", seasonFolder, i)
		writeDistinct(t, root, path)
		if i > 1 {
			if err := os.Remove(filepath.Join(root, fmt.Sprintf("%sShow - S01E01 v%d.mkv", seasonFolder, i-1))); err != nil {
				t.Fatal(err)
			}
		}
		runScan(t, r, library)
		ageFiles(t, r)
		ids = append(ids, fileIDOfPath(t, r, path))
	}
	for _, old := range ids[:2] {
		if got := successorOf(t, r, old); got != ids[2] {
			t.Errorf("%s leads to %s, want the file that plays", old, got)
		}
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files`); n != 1 {
		t.Errorf("%d file rows are left, want the one that exists", n)
	}
}

func TestADamagedFileNeverTakesAnEpisodeThatPlays(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	calls := stubPickyFFprobe(t)
	const good, broken = seasonFolder + "Show - S01E01 good.mkv", seasonFolder + "Show - S01E01 broken.mkv"
	writeDistinct(t, root, good)
	runScan(t, r, library)
	ageFiles(t, r)
	writeDistinct(t, root, broken)
	if got := runScan(t, r, library); got.Failed != 1 || got.Replaced != 0 {
		t.Errorf("scan result = %+v, want one failed file and nothing replaced", got)
	}
	if got := episodeFile(t, r, 1); got != good {
		t.Fatalf("the episode plays %q, want the file that can be read", got)
	}
	before, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := runScan(t, r, library), (models.ScanResult{Problems: models.FileProblemCounts{Unreadable: 1}}); got != want {
		t.Errorf("the next scan reports %+v, want the old damage as a problem of the library only", got)
	}
	if after, _ := os.ReadFile(calls); len(after) != len(before) {
		t.Errorf("a damaged file that did not change was read again: %s", after[len(before):])
	}
	if got := episodeFile(t, r, 1); got != good {
		t.Errorf("the next scan gave the episode to %q", got)
	}
}

func TestAnOverwrittenFileLosesItsOldMarkers(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const path = seasonFolder + "Show - S01E01.mkv"
	writeSized(t, root, path, 10)
	runScan(t, r, library)
	file, viewer := fileIDOfPath(t, r, path), seedViewer(t, r)
	for _, query := range []string{
		`INSERT INTO media_segments (media_file_id, segment_type, start_seconds, end_seconds, source) VALUES ($1, 'intro', 1, 30, 'test')`,
		`UPDATE media_files SET segments_analysed_at = NOW() WHERE id = $1`,
	} {
		if _, err := r.deps.DB.Exec(query, file); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO subtitle_offsets (user_id, media_file_id, offset_ms) VALUES ($1, $2, 500)`, viewer, file); err != nil {
		t.Fatal(err)
	}
	runScan(t, r, library)
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_segments`); n != 1 {
		t.Fatal("a scan without changes removed the markers")
	}
	writeSized(t, root, path, 30)
	if got, want := runScan(t, r, library), (models.ScanResult{Replaced: 1}); got != want {
		t.Errorf("scan result = %+v, want %+v", got, want)
	}
	if n := countRows(t, r, `SELECT (SELECT COUNT(*) FROM media_segments) + (SELECT COUNT(*) FROM subtitle_offsets)
		+ (SELECT COUNT(*) FROM media_files WHERE segments_analysed_at IS NOT NULL)`); n != 0 {
		t.Errorf("%d values measured on the old content are left", n)
	}
}

func TestEpisodePartNumber(t *testing.T) {
	for name, want := range map[string]int{
		"Show - S01E05 - part01.mkv":               1,
		"Show - S01E05 - part2 - The Title.mkv":    2,
		"Show - S01E05 - Teil 1-HEVC.mkv":          1,
		"Show - S01E05 (Part 2).mkv":               2,
		"Show.S01E05.cd2.avi":                      2,
		"Show - 1x05 - Partie 3.mkv":               3,
		"Kill Part 2 - S01E05 - The Title.mkv":     0,
		"Show - S01E05 - The Party 2.mkv":          0,
		"Show - S01E05 - Department 7.mkv":         0,
		"Show - S01E05 - The Title 1080p x265.mkv": 0,
		"Movie part2.mkv":                          0,
	} {
		if _, got := splitEpisodePart("tv/Show/" + name); got != want {
			t.Errorf("part of %q = %d, want %d", name, got, want)
		}
	}
}

func partOf(t *testing.T, r *Scanner, path string) int {
	t.Helper()
	return countRows(t, r, `SELECT COALESCE(MAX(tp.part_number), 0) FROM tv_episode_parts tp JOIN media_files mf ON mf.id = tp.media_file_id WHERE mf.file_path = $1`, path)
}

func TestTheSecondHalfOfAnEpisodeFollowsTheFirst(t *testing.T) {
	const first, second = seasonFolder + "Show - S01E05 - part1.mkv", seasonFolder + "Show - S01E05 - part2.mkv"
	for name, between := range map[string]func(*testing.T, *Scanner){
		"the first half came a day later":     ageFiles,
		"the first half came with the second": func(*testing.T, *Scanner) {},
	} {
		t.Run(name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			writeSized(t, root, second, 90)
			runScan(t, r, library)
			if got := episodeFile(t, r, 5); got != second {
				t.Fatalf("a lone part plays as %q, want it to hold the episode", got)
			}
			between(t, r)
			writeSized(t, root, first, 10)
			for scan := 1; scan <= 2; scan++ {
				result := runScan(t, r, library)
				if got := episodeFile(t, r, 5); got != first {
					t.Fatalf("scan %d: the episode plays %q, want its first part", scan, got)
				}
				if partOf(t, r, second) != 2 || partOf(t, r, first) != 0 {
					t.Fatalf("scan %d: the second half does not follow the first", scan)
				}
				if result.Problems.Duplicates != 0 {
					t.Errorf("scan %d counts %d duplicates", scan, result.Problems.Duplicates)
				}
			}
			viewer, firstFile := seedViewer(t, r), fileIDOfPath(t, r, first)
			seedProgress(t, r, viewer, firstFile, seriesMediaOf(t, r, first), "tv_series", 615)
			if err := os.Remove(filepath.Join(root, first)); err != nil {
				t.Fatal(err)
			}
			runScan(t, r, library)
			if got := episodeFile(t, r, 5); got != second || partOf(t, r, second) != 0 {
				t.Errorf("without its first part the episode plays %q as part %d, want the half that is left", got, partOf(t, r, second))
			}
			if got := positionOf(t, r, fileIDOfPath(t, r, second)); got != -1 {
				t.Errorf("the second half took the position %v of the first", got)
			}
		})
	}
}

func TestAnUnmarkedFileIsTheFirstPartOfItsSecondHalf(t *testing.T) {
	for name, c := range map[string]struct {
		first, second string
		part          int
	}{
		"the same name without the marker": {"Pilot", "Pilot - part02", 2},
		"with a codec behind the marker":   {"Pilot", "Pilot - part2-HEVC", 2},
		"with a codec behind the first":    {"Pilot-HEVC", "Pilot (Part 2)", 2},
		"another name is another version":  {"Pilot Uncut", "Pilot - part2", 0},
	} {
		t.Run(name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			first, second := seasonFolder+"Show - S01E05 - "+c.first+".mkv", seasonFolder+"Show - S01E05 - "+c.second+".mkv"
			writeSized(t, root, second, 90)
			runScan(t, r, library)
			writeSized(t, root, first, 80)
			want, count := first, models.ScanResult{Added: 1}
			if c.part == 0 {
				want, count = second, models.ScanResult{Problems: models.FileProblemCounts{Duplicates: 1}}
			}
			for scan := 1; scan <= 2; scan++ {
				if got := runScan(t, r, library); got != count {
					t.Fatalf("scan %d = %+v, want %+v", scan, got, count)
				}
				count.Added = 0
				if got := episodeFile(t, r, 5); got != want {
					t.Fatalf("scan %d: the episode plays %q, want %q", scan, got, want)
				}
				if got := partOf(t, r, second); got != c.part {
					t.Fatalf("scan %d: %q is part %d, want %d", scan, second, got, c.part)
				}
			}
		})
	}
}

func TestTheSecondPartMatchesTheFirstByName(t *testing.T) {
	for name, c := range map[string]struct {
		sizes         map[string]int
		first, second string
	}{
		"chapters under one episode number keep their own parts": {
			map[string]int{"Chapter 1 - part1": 70, "Chapter 2 - part1": 80, "Chapter 3 - part1": 75, "Chapter 1 - part2": 85, "Chapter 2 - part2": 60, "Chapter 3 - part2": 90},
			"Chapter 2 - part1", "Chapter 2 - part2",
		},
		"a second part under another spelling still follows": {
			map[string]int{"Pilots - part1": 70, "Pilot - part2": 80}, "Pilots - part1", "Pilot - part2",
		},
		"a second part in one version only follows the other version": {
			map[string]int{"Pilot - part1": 90, "Pilot - part1-HEVC": 70, "Pilot - part2-HEVC": 80}, "Pilot - part1", "Pilot - part2-HEVC",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			for title, size := range c.sizes {
				writeSized(t, root, seasonFolder+"Show - S01E05 - "+title+".mkv", size)
			}
			for scan := 1; scan <= 2; scan++ {
				runScan(t, r, library)
				if got, want := episodeFile(t, r, 5), seasonFolder+"Show - S01E05 - "+c.first+".mkv"; got != want {
					t.Fatalf("scan %d: the episode plays %q, want %q", scan, got, want)
				}
				if got := partOf(t, r, seasonFolder+"Show - S01E05 - "+c.second+".mkv"); got != 2 {
					t.Fatalf("scan %d: %q is part %d, want 2", scan, c.second, got)
				}
				if got := countRows(t, r, `SELECT COUNT(*) FROM tv_episode_parts`); got != 1 {
					t.Fatalf("scan %d: %d later parts, want one", scan, got)
				}
			}
		})
	}
}

func TestAWholeEpisodeReplacesItsParts(t *testing.T) {
	for _, folder := range []string{seasonFolder, "tv/Show/Season 01/"} {
		t.Run(folder, func(t *testing.T) {
			r, library, root := newScopedTVScanner(t, "tv")
			writeDistinct(t, root, folder+"Show - S01E05 - part1.mkv")
			writeDistinct(t, root, folder+"Show - S01E05 - part2.mkv")
			runScan(t, r, library)
			ageFiles(t, r)
			const whole = seasonFolder + "Show - S01E05 - 1080p.mkv"
			writeDistinct(t, root, whole)
			if got, want := runScan(t, r, library), (models.ScanResult{Replaced: 1, Problems: models.FileProblemCounts{Duplicates: 2}}); got != want {
				t.Errorf("scan result = %+v, want %+v", got, want)
			}
			if got := episodeFile(t, r, 5); got != whole {
				t.Errorf("the episode plays %q, want the whole file", got)
			}
			if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episode_parts`); n != 0 {
				t.Error("the second half still follows an episode that is whole now")
			}
		})
	}
}

func TestABetterSecondHalfReplacesOnlyTheSecondHalf(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	const first, second = seasonFolder + "Show - S01E05 - part1.mkv", seasonFolder + "Show - S01E05 - part2 - 720p.mkv"
	writeDistinct(t, root, first)
	writeDistinct(t, root, second)
	runScan(t, r, library)
	ageFiles(t, r)
	viewer, oldFile := seedViewer(t, r), fileIDOfPath(t, r, second)
	seedProgress(t, r, viewer, oldFile, seriesMediaOf(t, r, second), "tv_series", 615)
	const better = seasonFolder + "Show - S01E05 - part2 - 1080p.mkv"
	writeDistinct(t, root, better)
	runScan(t, r, library)
	if partOf(t, r, better) != 2 || partOf(t, r, second) != 0 || episodeFile(t, r, 5) != first {
		t.Fatalf("parts = %d for the new and %d for the old second half, episode on %q", partOf(t, r, better), partOf(t, r, second), episodeFile(t, r, 5))
	}
	newFile := fileIDOfPath(t, r, better)
	if got := successorOf(t, r, oldFile); got != newFile {
		t.Errorf("the old second half leads to %s, want the new one", got)
	}
	if got := positionOf(t, r, newFile); got != 615 {
		t.Errorf("position on the new second half = %v, want 615", got)
	}
}

func TestAFilmNamedForAnotherYearOrNumberKeepsItsHistoryToItself(t *testing.T) {
	for _, tc := range []struct {
		name, old, next string
		want            bool
	}{
		{"a better version", "Heat (1995) 720p.mkv", "Heat.1995.2160p.x265.mkv", false},
		{"a remake", "Dune (1984).mkv", "Dune (2021).mkv", true},
		{"a sequel", "Cars 2.mkv", "Cars 3 1080p.mkv", true},
		{"a sequel of a film without a number", "Cars.mkv", "Cars 3.mkv", true},
		{"a name without its year", "Heat.mkv", "Heat (1995).mkv", false},
	} {
		if got := namesAnotherFilm("movies/"+tc.old, "movies/"+tc.next); got != tc.want {
			t.Errorf("%s: another film = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAReencodedTrackLeavesNoOldRowBehind(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	album := insertMedia(t, r, library, "Album", "music", "music/Album/01 - One.mp3")
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET track_number = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`INSERT INTO media_files (media_id, file_path, track_number) VALUES ($1, $2, 1)`, album, "music/Album/01 - One.flac"); err != nil {
		t.Fatal(err)
	}
	oldFile := fileIDOfPath(t, r, "music/Album/01 - One.mp3")
	markMissing(t, r, "music/Album/01 - One.mp3")
	touch(t, root, "music/Album/01 - One.flac")
	r.carryHistoryToReplacedFiles(t.Context(), library, quietLogger())
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files`); n != 1 {
		t.Errorf("%d rows are left for one track", n)
	}
	if got := successorOf(t, r, oldFile); got != fileIDOfPath(t, r, "music/Album/01 - One.flac") {
		t.Error("the old track id leads nowhere")
	}
}
