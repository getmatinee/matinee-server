// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

package metadata

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/secret"
)

func TestCommittedDefaultKeysOpen(t *testing.T) {
	plain, err := secret.Open(sealedDefaultKeys, defaultKeysPassphrase)
	if err != nil {
		t.Fatalf("sealedDefaultKeys does not open with defaultKeysPassphrase: %v", err)
	}
	if plain == "" {
		return
	}
	decoder := json.NewDecoder(strings.NewReader(plain))
	decoder.DisallowUnknownFields()
	var keys models.MetadataProviderKeys
	if err := decoder.Decode(&keys); err != nil {
		t.Fatalf("sealedDefaultKeys holds no provider key set: %v", err)
	}
}

func TestSealedDefaultKeysRoundTrip(t *testing.T) {
	want := models.MetadataProviderKeys{TMDBAPIKey: "tmdb-default", TVDBAPIKey: "tvdb-default", TVDBPin: "1234"}
	sealed, err := SealDefaultKeys(want)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "tmdb-default") {
		t.Fatal("sealed value carries the key as text")
	}
	plain, err := secret.Open(sealed, defaultKeysPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	var got models.MetadataProviderKeys
	if err := json.Unmarshal([]byte(plain), &got); err != nil || got != want {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
}

func TestEffectiveProviderKeys(t *testing.T) {
	defaults := models.MetadataProviderKeys{TMDBAPIKey: "tmdb-default", TVDBAPIKey: "tvdb-default", TVDBPin: "default-pin"}
	cases := []struct {
		name      string
		own       models.MetadataProviderKeys
		want      models.MetadataProviderKeys
		defaulted []string
	}{
		{
			name:      "an empty field takes the default",
			own:       models.MetadataProviderKeys{},
			want:      defaults,
			defaulted: []string{"tmdb", "tvdb"},
		},
		{
			name:      "an own key wins over the default",
			own:       models.MetadataProviderKeys{TMDBAPIKey: "own-tmdb"},
			want:      models.MetadataProviderKeys{TMDBAPIKey: "own-tmdb", TVDBAPIKey: "tvdb-default", TVDBPin: "default-pin"},
			defaulted: []string{"tvdb"},
		},
		{
			name:      "a blank own key counts as none",
			own:       models.MetadataProviderKeys{TMDBAPIKey: "   "},
			want:      defaults,
			defaulted: []string{"tmdb", "tvdb"},
		},
		{
			name:      "an own TVDB key never borrows the default PIN",
			own:       models.MetadataProviderKeys{TVDBAPIKey: "own-tvdb"},
			want:      models.MetadataProviderKeys{TMDBAPIKey: "tmdb-default", TVDBAPIKey: "own-tvdb"},
			defaulted: []string{"tmdb"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, defaulted := EffectiveProviderKeys(tc.own, defaults)
			if got != tc.want {
				t.Fatalf("keys = %+v, want %+v", got, tc.want)
			}
			if len(defaulted) != len(tc.defaulted) {
				t.Fatalf("defaulted = %v, want %v", defaulted, tc.defaulted)
			}
			for _, id := range tc.defaulted {
				if !defaulted[id] {
					t.Fatalf("defaulted = %v, want %v", defaulted, tc.defaulted)
				}
			}
			if got.OMDbAPIKey != "" || defaulted["omdb"] {
				t.Fatal("OMDb has no default and must stay empty")
			}
		})
	}
}
