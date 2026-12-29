// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the extended-details fetch, whose cast cap the cast sync configures

package metadata

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func castCreditsServer(t *testing.T, members int) *TMDBProvider {
	t.Helper()
	entries := make([]string, 0, members)
	for i := range members {
		entries = append(entries, fmt.Sprintf(`{"id": %d, "name": "Actor %d", "character": "Role %d", "order": %d}`, 100+i, i, i, i))
	}
	body := `{"tagline": "", "credits": {"cast": [` + strings.Join(entries, ",") + `], "crew": []}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return &TMDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func TestExtendedCastLimit(t *testing.T) {
	cases := []struct {
		name      string
		available int
		limit     int
		want      int
	}{
		{"the configured cap wins over the default", 40, 25, 25},
		{"a cap above what TMDB lists keeps every actor", 8, 25, 8},
		{"zero means no cap at all", 40, 0, 40},
		{"the default cap keeps fifteen", 40, DefaultCastLimit, 15},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := castCreditsServer(t, tc.available)
			ext, err := p.GetExtended(false, "603", tc.limit)
			if err != nil {
				t.Fatalf("fetch extended: %v", err)
			}
			if len(ext.Cast) != tc.want {
				t.Errorf("kept %d cast members, want %d", len(ext.Cast), tc.want)
			}
		})
	}
}

func TestTheDefaultCastLimitBoundsASeriesFetch(t *testing.T) {
	p := castCreditsServer(t, 30)
	ext, err := p.GetExtended(true, "1396", DefaultCastLimit)
	if err != nil {
		t.Fatalf("fetch extended: %v", err)
	}
	if len(ext.Cast) != DefaultCastLimit {
		t.Errorf("kept %d cast members, want the default %d", len(ext.Cast), DefaultCastLimit)
	}
}
