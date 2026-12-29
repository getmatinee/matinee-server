// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for grouping the files of a multi-part movie into one item

package scanner

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

func TestGroupMovieParts(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  []string
	}{
		{
			name:  "two parts in one folder",
			paths: []string{"/m/Movie (2008)/Movie (2008) - part01.mkv", "/m/Movie (2008)/Movie (2008) - part02.mkv"},
			want:  []string{"Movie (2008): 1=Movie (2008) - part01.mkv 2=Movie (2008) - part02.mkv"},
		},
		{
			name: "three parts and an unrelated file",
			paths: []string{
				"/m/Epic/Epic.cd1.avi",
				"/m/Epic/Epic.cd2.avi",
				"/m/Epic/Epic.cd3.avi",
				"/m/Epic/Making Of.mkv",
			},
			want: []string{"Epic: 1=Epic.cd1.avi 2=Epic.cd2.avi 3=Epic.cd3.avi"},
		},
		{
			name:  "a lone part-looking file stays on its own",
			paths: []string{"/m/Movie/Movie - part1.mkv", "/m/Movie/Other.mkv"},
			want:  nil,
		},
		{
			name:  "parts of different movies never group",
			paths: []string{"/m/A/A - part1.mkv", "/m/A/B - part2.mkv"},
			want:  nil,
		},
		{
			name:  "different folders never group",
			paths: []string{"/m/A/Movie - part1.mkv", "/m/B/Movie - part2.mkv"},
			want:  nil,
		},
		{
			name:  "repeated part number keeps the files apart",
			paths: []string{"/m/Movie/Movie - part1.mkv", "/m/Movie/Movie.cd1.mkv"},
			want:  nil,
		},
		{
			name: "part words of real titles are not markers",
			paths: []string{
				"/m/Deathly Hallows Part 1 (2010)/Harry Potter and the Deathly Hallows Part 1 (2010).mkv",
				"/m/Deathly Hallows Part 2 (2011)/Harry Potter and the Deathly Hallows Part 2 (2011).mkv",
			},
			want: nil,
		},
		{
			name: "spaced part words in one folder are not markers either",
			paths: []string{
				"/m/Kill Bill/Kill Bill Vol. 1.mkv",
				"/m/Kill Bill/Kill Bill Vol. 2.mkv",
			},
			want: nil,
		},
		{
			name:  "bracketed and parenthesized markers group",
			paths: []string{"/m/Movie/Movie [CD1].mkv", "/m/Movie/Movie (cd 2).mkv"},
			want:  []string{"Movie: 1=Movie [CD1].mkv 2=Movie (cd 2).mkv"},
		},
		{
			name:  "mixed spelling of the same stem groups",
			paths: []string{"/m/Movie/movie-pt2.mkv", "/m/Movie/Movie-pt1.mkv"},
			want:  []string{"Movie: 1=Movie-pt1.mkv 2=movie-pt2.mkv"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := describeGroups(groupMovieParts(c.paths))
			want := append([]string(nil), c.want...)
			sort.Strings(want)
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("groupMovieParts(%v) = %v, want %v", c.paths, got, want)
			}
		})
	}
}

func TestMoviePartGroupTitleStem(t *testing.T) {
	parts := groupMovieParts([]string{"/m/Movie/Movie (2008).cd2.avi", "/m/Movie/Movie (2008).cd1.avi"})
	part, ok := parts["/m/Movie/Movie (2008).cd2.avi"]
	if !ok {
		t.Fatal("expected the second part to be grouped")
	}
	if got := part.group.titleStem(); got != "Movie (2008).avi" {
		t.Errorf("titleStem = %q, want %q", got, "Movie (2008).avi")
	}
	if got := guessTitleFromFilename(part.group.titleStem()); got != "Movie (2008)" {
		t.Errorf("title = %q, want %q", got, "Movie (2008)")
	}
}

// Renders each group as "base: number=filename ..." so a table case spells out the grouping in one line
func describeGroups(parts moviePartIndex) []string {
	var described []string
	for _, group := range parts.groups() {
		line := group.base + ":"
		for _, number := range group.partNumbers() {
			path := group.files[number]
			line += fmt.Sprintf(" %d=%s", number, path[strings.LastIndexByte(path, '/')+1:])
		}
		described = append(described, line)
	}
	sort.Strings(described)
	return described
}
