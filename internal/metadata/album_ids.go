// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The media columns that hold an album's provider ids, and the helpers every reader and writer of them goes through

package metadata

import (
	"database/sql"
	"strings"

	"github.com/google/uuid"
)

type AlbumIDColumn struct {
	Provider string
	Column   string
	Kinds    []string
}

// Order is the trust order when several ids are set, audiobook catalogs first since only they know a book's series
var AlbumIDColumns = []AlbumIDColumn{
	{Provider: "audible", Column: "audible_asin", Kinds: []string{"audiobook"}},
	{Provider: "storytel", Column: "storytel_id", Kinds: []string{"audiobook"}},
	{Provider: "audiodb", Column: "audiodb_id", Kinds: []string{"music"}},
	{Provider: "musicbrainz", Column: "musicbrainz_id", Kinds: []string{"music", "audiobook"}},
	{Provider: "discogs", Column: "discogs_id", Kinds: []string{"music"}},
}

// Keyed by provider token, and a provider without an id has no key
type StoredAlbumIDs map[string]string

// The media column for a provider token, "" for a token without one
func AlbumIDColumnFor(provider string) string {
	for _, c := range AlbumIDColumns {
		if c.Provider == provider {
			return c.Column
		}
	}
	return ""
}

// The provider tokens that answer for an album kind, in trust order
func AlbumProvidersForKind(kind string) []string {
	var out []string
	for _, c := range AlbumIDColumns {
		for _, k := range c.Kinds {
			if k == kind {
				out = append(out, c.Provider)
			}
		}
	}
	return out
}

// Holds when the media row carries any album provider id
var AlbumHasIDSQL = func() string {
	parts := make([]string, 0, len(AlbumIDColumns))
	for _, c := range AlbumIDColumns {
		parts = append(parts, "("+c.Column+" IS NOT NULL AND "+c.Column+" != '')")
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}()

// NULL is read as the empty string
var albumIDSelect = func() string {
	parts := make([]string, 0, len(AlbumIDColumns))
	for _, c := range AlbumIDColumns {
		parts = append(parts, "COALESCE("+c.Column+", '')")
	}
	return strings.Join(parts, ", ")
}()

func LoadStoredAlbumIDs(db *sql.DB, mediaID uuid.UUID) (StoredAlbumIDs, error) {
	values := make([]string, len(AlbumIDColumns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := db.QueryRow(`SELECT `+albumIDSelect+` FROM media WHERE id = $1`, mediaID).Scan(dest...); err != nil {
		return nil, err
	}
	ids := StoredAlbumIDs{}
	for i, c := range AlbumIDColumns {
		if values[i] != "" {
			ids[c.Provider] = values[i]
		}
	}
	return ids, nil
}

// The first stored id in trust order among the providers of the kind, or ""
func (ids StoredAlbumIDs) Provider(kind string) string {
	for _, provider := range AlbumProvidersForKind(kind) {
		if ids[provider] != "" {
			return provider
		}
	}
	return ""
}
