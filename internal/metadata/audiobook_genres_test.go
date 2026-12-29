// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the curated audiobook genre list, fed with the names Audible, MusicBrainz, tags and NFO files deliver

package metadata

import (
	"strings"
	"testing"
)

func TestAudiobookGenresNarrowToTheCuratedList(t *testing.T) {
	cases := []struct {
		name     string
		genres   []string
		language string
		want     string
	}{
		{"a kids detective ladder is a crime and a kids play", []string{"Detektive & Spannung", "Kinder-Hörbücher"}, "de-DE", "Krimi|Kinder"},
		{"catalog umbrellas and family life say nothing", []string{"Belletristik", "Familienleben", "Literatur & Belletristik", "Zeitgenössische Literatur"}, "de-DE", ""},
		{"a kids play tag is two genres", []string{"Hörspiel Kinder"}, "de-DE", "Kinder|Hörspiel"},
		{"format and tag garbage leaves only the play", []string{"Hoerspiel", "Hörspiel *", "Speech", "Non-Music", "Car On Cover", "Audiobooks in German"}, "de-DE", "Hörspiel"},
		{"true crime keeps its name", []string{"Biografien & Erinnerungen", "True Crime"}, "de-DE", "Biografie|True Crime"},
		{"fantasy leaves outrank the umbrella", []string{"Science Fiction & Fantasy", "Epic Fantasy", "Drachen & Fabelwesen"}, "de-DE", "Fantasy"},
		{"humor collects comedy and satire", []string{"Comedy & Humor", "Satire"}, "de-DE", "Humor"},
		{"fairy tales and classics", []string{"Märchen & Mythen", "Klassiker"}, "de-DE", "Märchen|Klassiker"},
		{"a podcast tag is a genre", []string{"Podcast"}, "de-DE", "Podcast"},
		{"a French library gets French names", []string{"Krimis", "Kids"}, "fr-FR", "Crime|Enfants"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(LocalizeGenres(tc.genres, tc.language, AudiobookGenres), "|"); got != tc.want {
				t.Errorf("LocalizeGenres(%v) = %q, want %q", tc.genres, got, tc.want)
			}
		})
	}
	if got := strings.Join(LocalizeGenres([]string{"Familienleben"}, "de-DE", MovieGenres), "|"); got != "Familienleben" {
		t.Errorf("a movie keeps an unknown genre, got %q", got)
	}
}

func TestAudiobookGenreChoices(t *testing.T) {
	choices := AudiobookGenreChoices("de-CH")
	if len(choices) != len(audiobookGenreOrder) || choices[0] != "Krimi" || choices[len(choices)-1] != "Podcast" {
		t.Errorf("choices = %v, want the %d curated genres from Krimi to Podcast", choices, len(audiobookGenreOrder))
	}
	for _, choice := range choices {
		if got := LocalizeGenres([]string{choice}, "de-CH", AudiobookGenres); len(got) != 1 || got[0] != choice {
			t.Errorf("choice %q does not survive the audiobook genre list, got %v", choice, got)
		}
	}
}

// Spellings claimed by two audiobook genres would turn one into the other
func TestEveryAudiobookGenreSpellingNamesOneGenre(t *testing.T) {
	owners := map[string]string{}
	for _, key := range audiobookGenreOrder {
		concept := genreConcepts[key]
		for _, group := range [][]string{mapValues(concept.names), mapValues(concept.bookNames), concept.aliases, concept.bookAliases} {
			for _, name := range group {
				fold := GenreFoldKey(name)
				if owner, ok := owners[fold]; ok && owner != key {
					t.Errorf("%q belongs to both %s and %s", name, owner, key)
				}
				owners[fold] = key
			}
		}
	}
}
