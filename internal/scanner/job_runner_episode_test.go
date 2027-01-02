// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for episode-number parsing, including multi-episode files

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

func TestParseEpisodeNumbers(t *testing.T) {
	cases := []struct {
		filename string
		want     []int
	}{
		{"Show.S01E01.mkv", []int{1}},
		{"Show.S01E01E02.mkv", []int{1, 2}},
		{"Show.S01E01-E02.mkv", []int{1, 2}},
		{"Show.S01E01-02.mkv", []int{1, 2}},
		{"Show.S01E01E02E03.mkv", []int{1, 2, 3}},
		{"Show.S01E01.E02.mkv", []int{1, 2}},
		{"Show S01E05 1080p.mkv", []int{5}},
		{"Show.S01E01-2020.mkv", []int{1}},
		{"Show.S01E01-720p.mkv", []int{1}},
		{"Show.S01E02E01.mkv", []int{2}},
		{"Show.S01E01E30.mkv", []int{1}},
		{"Show.1x05.mkv", []int{5}},
		{"Show.ep 7.mkv", []int{7}},
		{"Show.mkv", nil},
		{"Xenius - S2014E180 - Die Entstehung des Universums.mkv", []int{180}},
		{"Show.S2014E180-181.mkv", []int{180, 181}},
		{"Movie.1920x800.mkv", nil},
		{"Movie.1280x720.mkv", nil},
		{"Show.S00E00.Pilot.mkv", []int{0}},
		{"Show.S00E00E01.mkv", []int{0, 1}},
		{"Show.0x00.mkv", []int{0}},
		{"Show.2024.03.15.Guest.mkv", []int{315}},
		{"Show - 2024-03-15 - 24 Guests.mkv", []int{315}},
		{"Show 2024-12-01.mkv", []int{1201}},
		{"Show S03E07 2024-03-15.mkv", []int{7}},
		{"Episode 4.mkv", []int{4}},
		{"Show - Folge 12 - 24 Stunden.mkv", []int{12}},
		{"Lo show - Episodio 3.mkv", []int{3}},
		{"Season 2/04 - Title.mkv", []int{4}},
		{"Show/Season 2/04.mkv", []int{4}},
		{"Show/Staffel 2/04 - 24 Hours.mkv", []int{4}},
		{"Show/Season 1/01-02.mkv", []int{1, 2}},
		{"Show/Specials/03. Making of.mkv", []int{3}},
		{"Show/Season 1/2019 - Review.mkv", nil},
		{"Show/Season 1/1080p.mkv", nil},
		{"24/Season 1/24 - 05.mkv", []int{5}},
		{"4 Blocks (2017)/Season 1/4 Blocks - 03.mkv", []int{3}},
		{"Show/04 - Title.mkv", nil},
	}
	for _, c := range cases {
		got := parseEpisodeNumbers(nil, c.filename)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseEpisodeNumbers(%q) = %v, want %v", c.filename, got, c.want)
		}
	}
}

func TestParseSeasonNumber(t *testing.T) {
	cases := []struct {
		name string
		want int
	}{
		{"Season 01", 1},
		{"Staffel 3", 3},
		{"Saison 2", 2},
		{"S02", 2},
		{"Season 00", 0},
		{"Specials", 0},
		{"specials", 0},
		{"Special", 0},
		{"Season 12", 12},
		{"Season 2014", 2014},
		{"S2014", 2014},
		{"01 - First Year", 1},
		{"2019", 1},
		{"1999", 1},
		{"1080p", 1},
		{"720p", 1},
		{"1920x1080", 1},
		{"4K 2160p", 1},
		{"Volume 3", 3},
		{"150", 1},
		{"100", 100},
	}
	for _, c := range cases {
		if got := parseSeasonNumber(c.name); got != c.want {
			t.Errorf("parseSeasonNumber(%q) = %d, want %d", c.name, got, c.want)
		}
	}
	for _, name := range []string{"Specials", "Season 01", "Saison 2", "S05", "S2014"} {
		if !looksLikeSeasonDir(name) {
			t.Errorf("looksLikeSeasonDir(%q) = false, want true", name)
		}
	}
}

// Years in a movie name are not a season, and season zero is one
func TestSeasonFromEpisodeFilename(t *testing.T) {
	cases := []struct {
		filename string
		want     int
		stated   bool
	}{
		{"Xenius - S2014E180 - Die Entstehung des Universums.mkv", 2014, true},
		{"Show.S01E05.mkv", 1, true},
		{"Show.1x05.mkv", 1, true},
		{"Show.S00E01.Special.mkv", 0, true},
		{"Show.2024.03.15.Guest.mkv", 2024, true},
		{"Show.S03E07.2024.03.15.mkv", 3, true},
		{"Some.Movie.2019.mkv", 0, false},
		{"Show.mkv", 0, false},
	}
	for _, c := range cases {
		got, stated := seasonFromEpisodeFilename(c.filename)
		if got != c.want || stated != c.stated {
			t.Errorf("seasonFromEpisodeFilename(%q) = %d, %v, want %d, %v", c.filename, got, stated, c.want, c.stated)
		}
	}
}

// Stated numbers inside the filename range keep both rows of a two-parter, while one outside the range wins
func TestParseEpisodeNumbersMergesStatedNumber(t *testing.T) {
	cases := []struct {
		name     string
		filename string
		episode  string
		want     []int
	}{
		{"nfo naming the first of a two-parter keeps both", "Show.S01E01E02.mkv", "1", []int{1, 2}},
		{"nfo naming the second of a two-parter keeps both", "Show.S01E01E02.mkv", "2", []int{1, 2}},
		{"nfo outside the range overrides", "Show.S01E01E02.mkv", "12", []int{12}},
		{"nfo for a file without a number", "Show.mkv", "7", []int{7}},
		{"nfo stating episode zero", "Show.S00E00.mkv", "0", []int{0}},
		{"blank nfo number falls back to the name", "Show.S01E03.mkv", "", []int{3}},
		{"garbage nfo number falls back to the name", "Show.S01E03.mkv", "n/a", []int{3}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseEpisodeNumbers([]metadata.EpisodeNFOData{{Episode: c.episode}}, c.filename)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("parseEpisodeNumbers(%q, nfo %q) = %v, want %v", c.filename, c.episode, got, c.want)
			}
		})
	}
	if got := mergeEpisodeNumbers(filenameEpisodeNumbers("Show.S01E05-06.mkv"), 5); !reflect.DeepEqual(got, []int{5, 6}) {
		t.Errorf("plugin number inside the range = %v, want [5 6]", got)
	}
}

func TestMultiEpisodeFileWithNFOCreatesEveryRow(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	r.deps.AssetURLFromPath = func(string, string) *string { return nil }
	r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
	touch(t, root, "tv/Show/Season 1/Show - S01E01E02.mkv")
	nfo := "<episodedetails><title>Two Parter</title><plot>Both halves.</plot><season>1</season><episode>1</episode></episodedetails>"
	if err := os.WriteFile(filepath.Join(root, "tv/Show/Season 1/Show - S01E01E02.nfo"), []byte(nfo), 0o644); err != nil {
		t.Fatalf("write nfo: %v", err)
	}
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	seasonID := seedSeason(t, r, seriesID, 1)

	added, err := r.processTVEpisode(context.Background(), library, "Show", mediaID, seasonID, 1, filepath.Join(root, "tv/Show/Season 1/Show - S01E01E02.mkv"), nil, jobLogger(func(string, string) {}), map[string]knownMediaFile{}, nil)
	if err != nil {
		t.Fatalf("episode: %v", err)
	}
	if !added {
		t.Fatal("nothing was added")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM tv_episodes WHERE season_id = $1`, seasonID); n != 2 {
		t.Errorf("%d episode rows, want both halves of the file", n)
	}
}

func TestEachEpisodeOfAFileTakesItsOwnDocumentOfTheSidecar(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	r.deps.AssetURLFromPath = func(string, string) *string { return nil }
	r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
	touch(t, root, "tv/Show/Season 1/Show - S01E01E02.mkv")
	nfo := "<episodedetails><title>First Half</title><plot>Plot one.</plot><season>1</season><episode>1</episode></episodedetails>\n" +
		"<episodedetails><title>Second Half</title><plot>Plot two.</plot><season>1</season><episode>2</episode><aired>2020-05-02</aired></episodedetails>"
	if err := os.WriteFile(filepath.Join(root, "tv/Show/Season 1/Show - S01E01E02.nfo"), []byte(nfo), 0o644); err != nil {
		t.Fatalf("write nfo: %v", err)
	}
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")
	seasonID := seedSeason(t, r, seriesID, 1)
	if _, err := r.processTVEpisode(context.Background(), library, "Show", mediaID, seasonID, 1, filepath.Join(root, "tv/Show/Season 1/Show - S01E01E02.mkv"), nil, jobLogger(func(string, string) {}), map[string]knownMediaFile{}, nil); err != nil {
		t.Fatalf("episode: %v", err)
	}
	rows, err := r.deps.DB.Query(`SELECT episode_number, title, overview, air_date IS NOT NULL FROM tv_episodes WHERE season_id = $1 ORDER BY episode_number`, seasonID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var number int
		var title, overview string
		var aired bool
		if err := rows.Scan(&number, &title, &overview, &aired); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %s %v", number, title, overview, aired))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"1 First Half Plot one. false", "2 Second Half Plot two. true"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("episodes = %q, want %q", got, want)
	}
}

// Files that hold several episodes carry one document per episode, and each row takes the document that states its number
func TestASidecarWithSeveralEpisodesNamesEachOfThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Show - S01E01.nfo")
	body := `<?xml version="1.0" encoding="UTF-8"?>
<episodedetails><title>Part one</title><season>1</season><episode>1</episode></episodedetails>
<episodedetails><title>Part two</title><season>1</season><episode>2</episode></episodedetails>`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	metas, err := metadata.ReadEpisodeNFO(path)
	if err != nil || len(metas) != 2 {
		t.Fatalf("read %d documents, err %v", len(metas), err)
	}
	cases := []struct {
		name     string
		filename string
		want     []int
	}{
		{"a filename that spells out both keeps both", "Show.S01E01E02.mkv", []int{1, 2}},
		{"a filename that names the first only gets both", "Show.S01E01.mkv", []int{1, 2}},
		{"a filename without a number gets both", "Show.mkv", []int{1, 2}},
		{"a filename that spells out more keeps its own range", "Show.S01E01E02E03.mkv", []int{1, 2, 3}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseEpisodeNumbers(metas, c.filename); !reflect.DeepEqual(got, c.want) {
				t.Errorf("parseEpisodeNumbers = %v, want %v", got, c.want)
			}
		})
	}
	for episode, want := range map[int]string{1: "Part one", 2: "Part two"} {
		if doc := episodeDocFor(metas, episode); doc == nil || doc.Title != want {
			t.Errorf("episode %d takes %+v, want the document titled %q", episode, doc, want)
		}
	}
	if doc := episodeDocFor(metas, 3); doc != nil {
		t.Errorf("an episode no document states took %q", doc.Title)
	}
	if doc := episodeDocFor(metas[:1], 3); doc == nil || doc.Title != "Part one" {
		t.Error("a sidecar with one document describes every episode of its file")
	}
}

func TestEpisodeTitleLeavesOutTheNumber(t *testing.T) {
	for _, c := range []struct{ path, want string }{
		{"Show/Season 2/04 - The Title.mkv", "The Title"},
		{"Show/Season 2/04 - 24 Hours.mkv", "24 Hours"},
		{"Show/Season 2024/Show - 2024-03-15 - Guest Name.mkv", "Guest Name"},
		{"Show/Season 2024/Show 2024-03-15.mkv", "2024-03-15"},
		{"Show/Season 2/Show - S02E04 - The Title.mkv", "The Title"},
		{"Show/04 - The Title.mkv", "04 - The Title"},
		{"Show/Season 3/Show.S03E07.2024.03.15.mkv", ""},
	} {
		if got := episodeTitleFromFile("Show", c.path); got != c.want {
			t.Errorf("%s is titled %q, want %q", c.path, got, c.want)
		}
	}
}
