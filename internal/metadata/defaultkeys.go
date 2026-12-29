// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The provider keys every server shares until its admin enters its own, kept sealed so they never sit in the source as text

package metadata

import (
	"encoding/json"
	"log"
	"strings"
	"sync"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/secret"
)

// Sealing keeps the keys away from scanners and casual reading, not from anyone who runs this code
const defaultKeysPassphrase = "wky82I8zGSd0R30mbUlG5GEntdzOrCb4VziZPK85"

// Written by cmd/sealkeys
const sealedDefaultKeys = "s+d4yjxaFeZkcJkALJ7+Pum2W+FUj//LA3TJWAX9/xkXQSNrdkoFmufxS1+fxWkKVoU1dzM/OUXxlRCGeTjPhw70LEiJQ0cidwDRkaZsdDKUoBPJmUvVVn9iFp4wBU7P0S+ZPuU7c3iML8b6aPShplYz75v+roTY23XYPiD1CAeBVd236V62+Q=="

var DefaultProviderKeys = sync.OnceValue(func() models.MetadataProviderKeys {
	var keys models.MetadataProviderKeys
	plain, err := secret.Open(sealedDefaultKeys, defaultKeysPassphrase)
	if err == nil && plain != "" {
		err = json.Unmarshal([]byte(plain), &keys)
	}
	if err != nil {
		log.Printf("metadata: the bundled default provider keys do not open: %v", err)
		return models.MetadataProviderKeys{}
	}
	return keys
})

func SealDefaultKeys(keys models.MetadataProviderKeys) (string, error) {
	plain, err := json.Marshal(keys)
	if err != nil {
		return "", err
	}
	return secret.Seal(string(plain), defaultKeysPassphrase)
}

// The TVDB PIN belongs to the key it was issued with, so it only ever comes along with a default TVDB key
func EffectiveProviderKeys(own, defaults models.MetadataProviderKeys) (models.MetadataProviderKeys, map[string]bool) {
	effective := own
	defaulted := map[string]bool{}
	fill := func(id string, target *string, fallback string) bool {
		if strings.TrimSpace(*target) != "" || strings.TrimSpace(fallback) == "" {
			return false
		}
		*target = fallback
		defaulted[id] = true
		return true
	}
	fill("tmdb", &effective.TMDBAPIKey, defaults.TMDBAPIKey)
	if fill("tvdb", &effective.TVDBAPIKey, defaults.TVDBAPIKey) {
		effective.TVDBPin = defaults.TVDBPin
	}
	fill("omdb", &effective.OMDbAPIKey, defaults.OMDbAPIKey)
	fill("audiodb", &effective.AudioDBAPIKey, defaults.AudioDBAPIKey)
	fill("discogs", &effective.DiscogsToken, defaults.DiscogsToken)
	fill("fanarttv", &effective.FanartTVAPIKey, defaults.FanartTVAPIKey)
	return effective, defaulted
}
