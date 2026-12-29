// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

package metadata

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeneratedEpisodeLabelsNameNoEpisode(t *testing.T) {
	cases := []struct {
		name, german, english, want string
	}{
		{"a generated German label takes the English title", "Folge 1", "Chapter 01: Mirror", "Chapter 01: Mirror"},
		{"a real German title wins", "Würfel", "Dice", "Würfel"},
		{"generated labels in both languages leave the name empty so the stored title stays", "Folge 2", "Episode 2", ""},
		{"a missing German title takes the English one", "", "Pilot", "Pilot"},
		{"a title that only starts like a label is real", "Folge der Spur", "Trail", "Folge der Spur"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				name := tc.english
				if strings.HasPrefix(r.URL.Query().Get("language"), "de") {
					name = tc.german
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": name, "overview": "Plot", "season_number": 2, "episode_number": 1})
			}))
			t.Cleanup(srv.Close)
			tmdb := &TMDBProvider{APIKey: "episode-name-test", Language: "de-DE", client: srv.Client(), baseURL: srv.URL}
			details, err := tmdb.GetTVEpisodeDetails("68467", 2, 1)
			if err != nil {
				t.Fatal(err)
			}
			if details.Name != tc.want {
				t.Errorf("name = %q, want %q", details.Name, tc.want)
			}
		})
	}
}
