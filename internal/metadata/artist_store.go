// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The stored side of what TheAudioDB and the sidecars of an artist folder know about a music artist, keyed the way the artist listing groups albums

package metadata

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// TheAudioDB portraits are a few hundred pixels, so anything near this is not one
const maxArtistImageBytes = 5 << 20

func ArtistKey(name string) string {
	return strings.ToLower(norm.NFC.String(strings.TrimSpace(name)))
}

// Where an artist's portrait is cached. The key is hashed because a name may carry a slash or a dot
func ArtistThumbPath(cacheDir, key string) string {
	sum := sha1.Sum([]byte(key))
	return filepath.Join(cacheDir, "artists", hex.EncodeToString(sum[:])+".jpg")
}

// The row of an artist with what only the store knows about it
type StoredArtist struct {
	ArtistDetails
	ThumbPath      string
	LookupLanguage string
	FetchedAt      time.Time
}

// Nil when nobody looked the artist up yet
func LoadStoredArtist(ctx context.Context, db *sql.DB, name string) (*StoredArtist, error) {
	var stored StoredArtist
	var formed, born, died sql.NullInt32
	err := db.QueryRowContext(ctx, `
		SELECT name, audiodb_id, musicbrainz_id, biography, country, formed_year, born_year, died_year, genre, website,
		       thumb_path, lookup_language, fetched_at
		FROM artists WHERE name_key = $1`, ArtistKey(name)).
		Scan(&stored.Name, &stored.AudioDBID, &stored.MusicBrainzID, &stored.Biography, &stored.Country, &formed, &born, &died,
			&stored.Genre, &stored.Website, &stored.ThumbPath, &stored.LookupLanguage, &stored.FetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stored.FormedYear, stored.BornYear, stored.DiedYear = int(formed.Int32), int(born.Int32), int(died.Int32)
	return &stored, nil
}

// How the sidecars of an artist take part. The zero value leaves them out, and Write also saves artist.nfo into each folder of the artist
type ArtistSidecars struct {
	MediaRoot   string
	PreferLocal bool
	Write       bool
}

// Nil details record that no provider knows the artist. A portrait in the artist folder comes first
func StoreArtist(ctx context.Context, db *sql.DB, cacheDir, name, lookupLanguage string, details *ArtistDetails, sidecars ArtistSidecars) error {
	key := ArtistKey(name)
	if key == "" {
		return nil
	}
	if details == nil {
		details = &ArtistDetails{}
	}
	folders, local, err := artistSidecar(ctx, db, name, sidecars)
	if err != nil {
		return err
	}
	merged := *details
	var thumb string
	if err := db.QueryRowContext(ctx, `SELECT thumb_path FROM artists WHERE name_key = $1`, key).Scan(&thumb); err != nil && err != sql.ErrNoRows {
		return err
	}
	if local != nil {
		merged = merged.withSidecar(local.Details, sidecars.PreferLocal)
		if local.Portrait != "" {
			thumb = local.Portrait
		}
	}
	if thumb != "" {
		if _, err := os.Stat(thumb); err != nil {
			thumb = ""
		}
	}
	if thumb == "" && details.ThumbURL != nil && cacheDir != "" {
		if path, err := DownloadImage(ctx, *details.ThumbURL, ArtistThumbPath(cacheDir, key), maxArtistImageBytes); err == nil {
			thumb = path
		}
	}
	if err := upsertArtist(ctx, db, name, lookupLanguage, time.Now(), merged, thumb); err != nil {
		return err
	}
	return writeArtistSidecars(folders, name, merged, thumb, sidecars)
}

// Reads the artist folders without asking a provider. A new artist still counts as never looked up
func SyncArtistSidecars(ctx context.Context, db *sql.DB, name string, sidecars ArtistSidecars) error {
	if ArtistKey(name) == "" {
		return nil
	}
	folders, local, err := artistSidecar(ctx, db, name, sidecars)
	if err != nil || len(folders) == 0 {
		return err
	}
	stored, err := LoadStoredArtist(ctx, db, name)
	if err != nil {
		return err
	}
	if stored == nil {
		if local == nil {
			return nil
		}
		stored = &StoredArtist{}
	}
	merged, thumb := stored.ArtistDetails, stored.ThumbPath
	if local != nil {
		merged = merged.withSidecar(local.Details, sidecars.PreferLocal)
		if local.Portrait != "" {
			thumb = local.Portrait
		}
		fetched := stored.FetchedAt
		if fetched.IsZero() {
			fetched = time.Now()
		}
		if err := upsertArtist(ctx, db, name, stored.LookupLanguage, fetched, merged, thumb); err != nil {
			return err
		}
	}
	return writeArtistSidecars(folders, name, merged, thumb, sidecars)
}

// The folders of the artist and what the first of them with a sidecar says, both empty when sidecars take no part
func artistSidecar(ctx context.Context, db *sql.DB, name string, sidecars ArtistSidecars) ([]ArtistFolder, *ArtistSidecar, error) {
	if sidecars.MediaRoot == "" {
		return nil, nil, nil
	}
	folders, err := ArtistFolders(ctx, db, sidecars.MediaRoot, name)
	if err != nil {
		return nil, nil, err
	}
	for _, folder := range folders {
		if local := ReadArtistSidecar(folder.Dir); local != nil {
			return folders, local, nil
		}
	}
	return folders, nil, nil
}

// The first failure is returned after every folder had its turn, since one read-only share must not keep the others from their file
func writeArtistSidecars(folders []ArtistFolder, name string, details ArtistDetails, thumb string, sidecars ArtistSidecars) error {
	if !sidecars.Write {
		return nil
	}
	var first error
	for _, folder := range folders {
		if err := writeArtistNFO(folder, name, details, thumb); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func upsertArtist(ctx context.Context, db *sql.DB, name, lookupLanguage string, fetchedAt time.Time, details ArtistDetails, thumb string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO artists (name_key, name, audiodb_id, musicbrainz_id, biography, lookup_language, country,
		                     formed_year, born_year, died_year, genre, website, thumb_path, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (name_key) DO UPDATE SET
		    name = excluded.name, audiodb_id = excluded.audiodb_id, musicbrainz_id = excluded.musicbrainz_id,
		    biography = excluded.biography, lookup_language = excluded.lookup_language, country = excluded.country,
		    formed_year = excluded.formed_year, born_year = excluded.born_year, died_year = excluded.died_year,
		    genre = excluded.genre, website = excluded.website, thumb_path = excluded.thumb_path, fetched_at = excluded.fetched_at`,
		ArtistKey(name), strings.TrimSpace(name), details.AudioDBID, details.MusicBrainzID, details.Biography, lookupLanguage,
		details.Country, nullYear(details.FormedYear), nullYear(details.BornYear), nullYear(details.DiedYear),
		details.Genre, details.Website, thumb, fetchedAt)
	return err
}

func nullYear(year int) any {
	if year <= 0 {
		return nil
	}
	return year
}
