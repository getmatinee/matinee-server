// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests which subtitle files beside a video belong to it

package transcode

import (
	"slices"
	"testing"
)

func TestASubtitleBelongsToTheVideoItIsNamedAfter(t *testing.T) {
	cases := []struct {
		name  string
		video string
		names []string
		want  []string
	}{
		{"a longer word is another title", "Alien.mkv", []string{"Alien.mkv", "Aliens.srt", "Alien.en.srt", "Alien.srt"}, []string{"en", "und"}},
		{"another number is another episode", "Show 1.mkv", []string{"Show 1.mkv", "Show 10.srt", "Show 1.de.srt"}, []string{"de"}},
		{"the closest video takes it", "Alien.mkv", []string{"Alien.mkv", "Alien Covenant.mkv", "Alien Covenant.en.srt"}, nil},
		{"the longer name gets its own", "Alien Covenant.mkv", []string{"Alien.mkv", "Alien Covenant.mkv", "Alien Covenant.en.srt"}, []string{"en"}},
		{"a language straight behind a bracket", "Film (2018).mkv", []string{"Film (2018).mkv", "Film (2018)en.srt"}, []string{"en"}},
		{"a language glued to a word is part of the word", "Her.mkv", []string{"Her.mkv", "Herde.srt"}, nil},
		{"a numbered copy of the video does not take its subtitle", "Film.mkv", []string{"Film.mkv", "Film.en.mkv.part", "Film.en.srt"}, []string{"en"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, sub := range SidecarSubtitlesAmong("/media/"+c.video, c.names) {
				got = append(got, sub.Language)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("languages = %v, want %v", got, c.want)
			}
		})
	}
}
