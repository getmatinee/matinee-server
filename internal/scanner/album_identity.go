// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Takes a wrong catalog identity back off an album so the next search starts from its folder instead of the wrong title

package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"path"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Two rips of one play are common, while three folders on one product are a wrong match
const sharedCatalogIDLimit = 3

// Resets every unlocked audiobook whose Audible or Storytel id is shared by sharedCatalogIDLimit or more albums
func (r *Scanner) healContradictedAudiobookMatches(ctx context.Context, library *models.Library, logf jobLogger) {
	type sharedAlbum struct {
		id   uuid.UUID
		path string
	}
	var albums []sharedAlbum
	for _, column := range []string{metadata.AlbumIDColumnFor("audible"), metadata.AlbumIDColumnFor("storytel")} {
		rows, err := r.deps.DB.QueryContext(ctx, `
			SELECT m.id, (SELECT mf.file_path FROM media_files mf WHERE mf.media_id = m.id ORDER BY mf.file_path LIMIT 1)
			FROM media m
			WHERE m.library_id = $1 AND m.media_type = 'audiobook' AND m.metadata_locked = FALSE
			  AND m.`+column+` IN (
			      SELECT `+column+` FROM media
			      WHERE library_id = $1 AND media_type = 'audiobook' AND COALESCE(`+column+`, '') <> ''
			      GROUP BY `+column+` HAVING COUNT(*) >= $2)`, library.ID, sharedCatalogIDLimit)
		if err != nil {
			logf.Warnf("Could not look for audiobooks that share one catalog match: %v", err)
			return
		}
		for rows.Next() {
			var album sharedAlbum
			var path *string
			if err := rows.Scan(&album.id, &path); err != nil {
				r.deps.LogDebug("heal: skipped a row that failed to scan: %v", err)
				continue
			}
			if path != nil {
				album.path = *path
			}
			albums = append(albums, album)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			logf.Warnf("Could not look for audiobooks that share one catalog match: %v", err)
			return
		}
	}
	reset := 0
	for _, album := range albums {
		if ctx.Err() != nil {
			return
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, album.path)
		if fullPath == "" {
			continue
		}
		if err := r.resetAlbumIdentity(ctx, library, album.id, fullPath, true); err != nil {
			logf.Warnf("Could not remove the shared catalog match of %s: %v", fullPath, err)
			continue
		}
		reset++
	}
	if reset > 0 {
		logf.Infof("Removed the catalog match of %d audiobooks that shared one catalog book, they are searched again under their folder names", reset)
	}
}

// Puts back the folder title, track artists, rip cover and tag genres, and leaves a locked album alone
func (r *Scanner) resetAlbumIdentity(ctx context.Context, library *models.Library, mediaID uuid.UUID, mediaPath string, rewriteNFO bool) error {
	albumDir := metadata.AlbumDirForTrack(mediaPath)
	title, _ := metadata.ParseAlbumFolderName(filepath.Base(albumDir))
	artist, err := r.trackArtistsCredit(ctx, mediaID)
	if err != nil {
		return err
	}
	var poster, backdrop *string
	var posterChosen, backdropChosen bool
	if err := r.deps.DB.QueryRowContext(ctx, `SELECT poster_url, backdrop_url, poster_chosen, backdrop_chosen FROM media WHERE id = $1`, mediaID).
		Scan(&poster, &backdrop, &posterChosen, &backdropChosen); err != nil {
		return err
	}
	if !posterChosen {
		poster = keepFilesArtwork(poster, "poster")
	}
	if !backdropChosen {
		backdrop = keepFilesArtwork(backdrop, "backdrop")
	}
	if coverDir, cover := findAlbumCover(musicAlbumUnit{dir: albumDir}); poster == nil && cover != "" && r.deps.AssetURLFromPath != nil {
		poster = r.deps.AssetURLFromPath(coverDir, cover)
	}

	sets := []string{"title = $2", "album_artist = NULLIF($3, '')", "poster_url = $4", "backdrop_url = $5",
		"overview = NULL", "narrator = NULL", "release_date = NULL",
		"metadata_status = 'pending'", "metadata_attempted_at = NULL", "updated_at = NOW()"}
	for _, column := range metadata.AlbumIDColumns {
		sets = append(sets, column.Column+" = NULL")
	}
	result, err := r.deps.DB.ExecContext(ctx, `UPDATE media SET `+strings.Join(sets, ", ")+` WHERE id = $1 AND metadata_locked = FALSE`,
		mediaID, title, artist, poster, backdrop)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}

	settings := r.deps.MetadataSettingsForLibrary(library)
	tagGenres, err := metadata.AlbumTagGenres(ctx, r.deps.DB, mediaID)
	if err != nil {
		return err
	}
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	genres := metadata.CleanMusicGenres(tagGenres)
	if mediatype.IsAudiobook(mapLibraryMediaType(library.LibraryType)) {
		genres = metadata.LocalizeGenres(tagGenres, settings.ProviderLanguage, metadata.AudiobookGenres)
	}
	if err := apply.ApplyGenres(mediaID, genres, true); err != nil {
		return err
	}
	// The old sidecar still names the wrong book, and a scan would read its title and id straight back
	if rewriteNFO && settings.WriteNFO {
		if err := metadata.WriteAlbumNFOFromDB(ctx, r.deps.DB, mediaID, mediaPath, metadata.ArtworkPaths{}, metadata.IdentityNFO); err != nil {
			return fmt.Errorf("album.nfo not rewritten: %w", err)
		}
	}
	return nil
}

// One name, or Various Artists when the stored track artists differ
func (r *Scanner) trackArtistsCredit(ctx context.Context, mediaID uuid.UUID) (string, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT DISTINCT artist FROM media_files WHERE media_id = $1 AND COALESCE(artist, '') <> ''`, mediaID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	artists := map[string]struct{}{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		artists[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return albumArtistOf(artists), nil
}

func albumArtistOf(artists map[string]struct{}) string {
	switch len(artists) {
	case 0:
		return ""
	case 1:
		for name := range artists {
			return name
		}
	}
	return metadata.VariousArtists
}

// Keeps an artwork URL unless it points at an image Matinee downloaded, which belongs to the identity being removed
func keepFilesArtwork(assetURL *string, imageType string) *string {
	if assetURL == nil || *assetURL == "" {
		return nil
	}
	path := *assetURL
	if p := metadata.AssetPathFromURL(*assetURL); p != "" {
		path = p
	}
	if metadata.IsDownloadedImagePath(path, imageType) {
		return nil
	}
	return assetURL
}

// Clears the match of loose tracks in an artist folder whose album folder below owns the id, as a sidecar left by another tool produces
func (r *Scanner) healCollectionFolderMatches(ctx context.Context, library *models.Library, logf jobLogger) {
	cleared := 0
	for _, provider := range metadata.AlbumProvidersForKind("music") {
		column := metadata.AlbumIDColumnFor(provider)
		groups, err := r.sharedCatalogGroups(library, column)
		if err != nil {
			return
		}
		for _, members := range groups {
			for _, album := range members {
				owner := albumFolderBelow(album, members)
				if owner == nil {
					continue
				}
				fullPath := mediapath.Resolve(r.deps.Config.MediaPath, album.path)
				if err := r.resetAlbumIdentity(ctx, library, album.id, fullPath, false); err != nil {
					logf.Warnf("Could not clear the catalog match of %s: %v", path.Dir(album.path), err)
					continue
				}
				cleared++
				logf.Infof("Cleared the catalog match of the loose tracks in %s, the album folder %s below it carries the same id",
					path.Dir(album.path), path.Base(path.Dir(owner.path)))
			}
		}
	}
	if cleared > 0 {
		logf.Warnf("Removed the catalog match of %d albums whose files are loose tracks in an artist folder", cleared)
	}
}

// Credit to the artist the folder is named after is what tells a collection folder from a real album
func albumFolderBelow(loose sharedCatalogAlbum, members []sharedCatalogAlbum) *sharedCatalogAlbum {
	if loose.locked || loose.path == "" {
		return nil
	}
	dir := path.Dir(loose.path)
	for _, other := range members {
		if other.id == loose.id || other.path == "" || other.artist == "" {
			continue
		}
		if !strings.HasPrefix(path.Dir(other.path), dir+"/") {
			continue
		}
		if metadata.ArtistKey(path.Base(dir)) == metadata.ArtistKey(other.artist) {
			return &other
		}
	}
	return nil
}
