// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Registry of external metadata providers contributed at runtime by plugins

package metadata

import (
	"sort"
	"strings"
	"sync"
)

// Its id joins the per-library provider priority like a built-in one, and mediaType is "movie" or "tv_series"
type ExternalProvider interface {
	ProviderID() string
	SupportsMediaType(mediaType string) bool
	Search(query string, year *int, mediaType string) ([]SearchResult, error)
	MovieDetails(id string) (*MovieDetails, error)
	TVDetails(id string) (*TVDetails, error)
}

// Built-in provider names an external provider may not shadow
var builtinProviderIDs = map[string]bool{
	"local": true, "tmdb": true, "tvdb": true, "omdb": true,
	"audiodb": true, "musicbrainz": true, "discogs": true,
	"audible": true, "storytel": true,
}

func IsBuiltinProviderID(id string) bool { return builtinProviderIDs[strings.ToLower(id)] }

var (
	externalMu        sync.RWMutex
	externalProviders = map[string]ExternalProvider{}
)

func RegisterExternalProvider(p ExternalProvider) {
	externalMu.Lock()
	externalProviders[strings.ToLower(p.ProviderID())] = p
	externalMu.Unlock()
}

func UnregisterExternalProvider(id string) {
	externalMu.Lock()
	delete(externalProviders, strings.ToLower(id))
	externalMu.Unlock()
}

func ExternalProviderByID(id string) (ExternalProvider, bool) {
	externalMu.RLock()
	defer externalMu.RUnlock()
	p, ok := externalProviders[strings.ToLower(id)]
	return p, ok
}

func ExternalProviderIDs() []string {
	externalMu.RLock()
	ids := make([]string, 0, len(externalProviders))
	for id := range externalProviders {
		ids = append(ids, id)
	}
	externalMu.RUnlock()
	sort.Strings(ids)
	return ids
}
