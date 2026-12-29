// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the spelling rules every genre and keyword passes, and that two spellings of one name intern as one row

package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

func TestNormalizeVocabularyName(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"an all-lowercase name is title cased", "alternative rock", "Alternative Rock"},
		{"a mixed-case name keeps its spelling", "deep House", "deep House"},
		{"an acronym is never reshaped", "EDM", "EDM"},
		{"an entity is decoded", "Rock &amp; Roll", "Rock & Roll"},
		{"a truncated entity loses its tail", "Electronica &amp", "Electronica"},
		{"whitespace collapses", "  Hard   Bop\n", "Hard Bop"},
		{"a name without letters or digits is rejected", "????", ""},
		{"an empty name is rejected", "   ", ""},
		{"a leading digit stays a digit", "80s pop", "80s Pop"},
		{"a hyphenated name is cased on both sides", "hip-hop", "Hip-Hop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeVocabularyName(tc.value); got != tc.want {
				t.Errorf("NormalizeVocabularyName(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestSplitVocabularyNames(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  []string
	}{
		{"a comma-joined tag becomes one name each", "Dance,House,Trance", []string{"Dance", "House", "Trance"}},
		{"a semicolon joins names too", "Bluegrass; Gospel", []string{"Bluegrass", "Gospel"}},
		{"the parts are normalized", "deep house , TECHNO", []string{"Deep House", "TECHNO"}},
		{"empty parts fall away", "Rock,,;", []string{"Rock"}},
		{"a single name passes through", "Documentary", []string{"Documentary"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitVocabularyNames(tc.value)
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("SplitVocabularyNames(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestApplyVocabularyInternsOneRowPerName(t *testing.T) {
	db := dbtest.Open(t)
	mediaID := uuid.New()
	if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, $2, 'music')`, mediaID, "Test Album"); err != nil {
		t.Fatalf("insert media: %v", err)
	}
	ctx := &ApplyContext{Context: context.Background(), DB: db}
	if err := ctx.ApplyGenres(mediaID, []string{"Deep House", "deep house", "deep House"}, false); err != nil {
		t.Fatal(err)
	}
	if err := ctx.ApplyGenres(mediaID, []string{"Dance,House;Trance", "Electronica &amp", "????"}, false); err != nil {
		t.Fatal(err)
	}

	rows, err := db.Query(`SELECT name FROM genres ORDER BY name`)
	if err != nil {
		t.Fatalf("read genres: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan genre: %v", err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("read genres: %v", err)
	}
	want := "Dance|Deep House|Electronica|House|Trance"
	if got := strings.Join(names, "|"); got != want {
		t.Errorf("genres = %s, want %s", got, want)
	}

	var linked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_genres WHERE media_id = $1`, mediaID).Scan(&linked); err != nil {
		t.Fatalf("count links: %v", err)
	}
	if linked != 4 {
		t.Errorf("linked genres = %d, want 4", linked)
	}
}

func TestVocabularyReplacementRetainsLinksOnFailure(t *testing.T) {
	for _, vocabulary := range []string{"genres", "keywords"} {
		for _, failure := range []string{"insert", "cancel", "empty"} {
			t.Run(vocabulary+"/"+failure, func(t *testing.T) {
				db := dbtest.Open(t)
				id := uuid.New()
				if _, err := db.Exec(`INSERT INTO media(id,title,media_type) VALUES($1,'Film','movie')`, id); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				apply := &ApplyContext{Context: ctx, DB: db}
				write := func(id uuid.UUID, names []string) error { return apply.ApplyGenres(id, names, false) }
				if vocabulary == "keywords" {
					write = func(id uuid.UUID, names []string) error {
						return apply.ApplyMovieDetails(id, "film.mkv", &MovieDetails{TitleDetails: TitleDetails{Title: "Film", Keywords: names}}, "")
					}
				}
				if err := write(id, []string{"Original"}); err != nil {
					t.Fatal(err)
				}
				names := []string{"Replacement"}
				switch failure {
				case "insert":
					defer dbtest.FailWrites(t, db, "media_"+vocabulary, "INSERT")()
				case "cancel":
					cancel()
				case "empty":
					names = []string{"????", " "}
				}
				if err := write(id, names); (err != nil) != (failure != "empty") {
					t.Fatalf("replacement error = %v", err)
				}
				var count int
				column := strings.TrimSuffix(vocabulary, "s") + "_id"
				if err := db.QueryRow(`SELECT COUNT(*) FROM media_`+vocabulary+` links JOIN `+vocabulary+` names ON names.id=links.`+column+` WHERE links.media_id=$1 AND names.name='Original'`, id).Scan(&count); err != nil || count != 1 {
					t.Fatalf("original links = %d, error = %v", count, err)
				}
			})
		}
	}
}
