// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The metadata_refresh job, with the incremental fill-missing refresh and the full re-download and re-identify reset per library type

package scanner

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func (r *Scanner) runMetadataRefreshJob(ctx context.Context, job *models.LibraryJob, logf jobLogger, report progressReporter) error {
	library, err := r.deps.LoadLibrary(job.LibraryID)
	if err != nil {
		return err
	}

	if library.PluginID != "" {
		logf.Infof("A plugin fills this library, so a scan brings its details up to date")
		return nil
	}

	mode, _ := job.Payload["mode"].(string)
	if mode == "nfo" {
		return r.rewriteLibrarySidecars(ctx, library, logf, report)
	}

	if libraryWithoutProviders(library) {
		logf.Infof("This library type has no metadata providers; nothing to refresh")
		return nil
	}

	reidentify, _ := job.Payload["reidentify"].(bool)

	if mode != "reset" {
		return r.runIncrementalMetadataRefresh(ctx, library, logf, report)
	}

	useStoredIDs := !reidentify
	if strings.EqualFold(library.LibraryType, "tv") {
		return r.refreshTVLibraryMetadata(ctx, library, useStoredIDs, logf, report)
	}
	if strings.EqualFold(library.LibraryType, "documentary") {
		// Documentary libraries hold both flat documentaries and documentary series
		if err := r.refreshGenericLibraryMetadata(ctx, library, useStoredIDs, logf, report); err != nil {
			return err
		}
		return r.refreshTVLibraryMetadata(ctx, library, useStoredIDs, logf, report)
	}
	if mediatype.IsAudioLibrary(library.LibraryType) {
		if !reidentify {
			r.healAudioLibrary(ctx, library, logf)
		}
		return r.refreshMusicLibraryMetadata(ctx, library, reidentify, logf, report)
	}
	return r.refreshGenericLibraryMetadata(ctx, library, useStoredIDs, logf, report)
}

func (r *Scanner) refreshMusicLibraryMetadata(ctx context.Context, library *models.Library, reidentify bool, logf jobLogger, report progressReporter) error {
	if !hasRemoteProvider(r.deps.MetadataSettingsForLibrary(library)) {
		logf.Infof(refreshSkippedMessage)
		r.backfillAlbumBackdrops(ctx, library, logf)
		return nil
	}

	rows, err := r.deps.DB.Query(`
		SELECT m.id, m.title, (
			SELECT mf.file_path FROM media_files mf
			WHERE mf.media_id = m.id ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
		)
		FROM media m
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.AudioSQL+`
		  AND m.metadata_locked = FALSE
		ORDER BY m.created_at
	`, library.ID)
	if err != nil {
		return fmt.Errorf("failed to query albums: %w", err)
	}
	defer rows.Close()

	type albumItem struct {
		mediaID  uuid.UUID
		title    string
		filePath sql.NullString
	}
	var items []albumItem
	for rows.Next() {
		var item albumItem
		if err := rows.Scan(&item.mediaID, &item.title, &item.filePath); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to query albums: %w", err)
	}

	total := len(items)
	refreshed := 0
	var busy int64
	pauses := &providerWait{left: providerWaitBudget}
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil && total > 0 {
			report((i*100)/total, item.title)
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, item.filePath.String)
		if fullPath == "" {
			logf.Debugf("Skipping %s: file not found", item.title)
			continue
		}
		logf.Debugf("Refreshing metadata for: %s", item.title)
		if err := pauses.ask(ctx, logf, func() error {
			return r.FetchAndApplyAlbumMetadata(ctx, library, item.mediaID, fullPath, true, reidentify)
		}); err != nil {
			if logFetchMiss(logf, item.title, err) {
				busy++
			}
			continue
		}
		refreshed++
	}

	r.backfillAlbumBackdrops(ctx, library, logf)
	logf.Infof("Metadata refresh complete: %d albums refreshed, %d skipped or failed", refreshed, total-refreshed)
	logBusyProviders(logf, busy)
	return ctx.Err()
}

// Local changes are imported even when the video itself has not changed
func (r *Scanner) runIncrementalMetadataRefresh(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	if strings.EqualFold(library.LibraryType, "tv") || strings.EqualFold(library.LibraryType, "documentary") {
		r.refreshLocalEpisodeMetadata(ctx, library, logf)
		r.healIncompleteEpisodes(ctx, library, logf, time.Time{})
	}
	if mediatype.IsAudioLibrary(library.LibraryType) {
		if err := r.refreshTrackTags(ctx, library, logf); err != nil {
			return err
		}
	}
	r.refreshLocalTitles(ctx, library, logf)
	if mediatype.IsAudioLibrary(library.LibraryType) {
		r.syncArtistSidecars(ctx, library, logf)
		r.backfillAlbumBackdrops(ctx, library, logf)
		r.healAudioLibrary(ctx, library, logf)
	}
	return r.retryUnmatchedLibraryMetadata(ctx, library, logf, report, time.Time{})
}

// One title of a library with the place its sidecar belongs to. path is the folder of a series and the first file of anything else
type sidecarTitle struct {
	mediaID   uuid.UUID
	title     string
	mediaType string
	path      string
	locked    bool
	stored    metadata.ProviderIDs
	changedAt time.Time
}

func (r *Scanner) librarySidecarTitles(ctx context.Context, library *models.Library) ([]sidecarTitle, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT m.id, m.title, m.media_type, m.metadata_locked, m.updated_at,
		       COALESCE(CAST(m.tmdb_id AS TEXT), ''), COALESCE(CAST(m.tvdb_id AS TEXT), ''), COALESCE(m.imdb_id, ''),
		       COALESCE(tv.root_path, ''), COALESCE((
			SELECT mf.file_path FROM media_files mf
			WHERE mf.media_id = m.id ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
		), '')
		FROM media m
		LEFT JOIN tv_series tv ON tv.media_id = m.id
		WHERE m.library_id = $1
		ORDER BY m.title`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var titles []sidecarTitle
	for rows.Next() {
		var item sidecarTitle
		var rootPath, filePath string
		var changedAt sql.NullTime
		if err := rows.Scan(&item.mediaID, &item.title, &item.mediaType, &item.locked, &changedAt, &item.stored.TMDB, &item.stored.TVDB, &item.stored.IMDB, &rootPath, &filePath); err != nil {
			return nil, err
		}
		item.changedAt = changedAt.Time
		if mediatype.IsSeries(item.mediaType) {
			item.path = mediapath.Resolve(r.deps.Config.MediaPath, rootPath)
		} else {
			item.path = mediapath.Resolve(r.deps.Config.MediaPath, filePath)
		}
		if item.path != "" {
			titles = append(titles, item)
		}
	}
	return titles, rows.Err()
}

// The sidecar of a title, empty when it has none
func (t sidecarTitle) sidecarPath() string {
	switch {
	case mediatype.IsSeries(t.mediaType):
		return metadata.FindTVShowNFO(t.path)
	case mediatype.IsAlbum(t.mediaType):
		return metadata.FindAlbumNFO(metadata.AlbumDirForTrack(t.path))
	}
	return metadata.FindMovieNFO(filepath.Dir(t.path), strings.TrimSuffix(filepath.Base(t.path), filepath.Ext(t.path)))
}

// False for an empty path and for a file the row was written after, so an older file never overwrites an edit made in Matinee
func (t sidecarTitle) editedSince(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.ModTime().After(t.changedAt)
}

func (t sidecarTitle) artworkSince(art *metadata.LocalArtwork) *metadata.LocalArtwork {
	if art == nil {
		return nil
	}
	fresh := &metadata.LocalArtwork{}
	if t.editedSince(art.PosterPath) {
		fresh.PosterPath = art.PosterPath
	}
	if t.editedSince(art.BackdropPath) {
		fresh.BackdropPath = art.BackdropPath
	}
	return fresh
}

// Imports a sidecar or an image only when it changed after the row. Every other title gets the add date of its sidecar alone
func (r *Scanner) refreshLocalTitles(ctx context.Context, library *models.Library, logf jobLogger) {
	titles, err := r.librarySidecarTitles(ctx, library)
	if err != nil {
		logf.Warnf("Could not list titles for local refresh: %v", err)
		return
	}
	settings := r.deps.MetadataSettingsForLibrary(library)
	settings.PreferLocal = true
	apply := metadata.ApplyContext{Context: ctx, DB: r.deps.DB, Settings: settings, RespectLock: true, AssetURL: r.deps.AssetURLFromPath}
	imported := 0
	for _, item := range titles {
		if ctx.Err() != nil {
			return
		}
		if mediatype.IsSeries(item.mediaType) {
			r.refreshSeasonDates(ctx, item.mediaID)
		}
		nfoPath := item.sidecarPath()
		if item.locked || !item.editedSince(nfoPath) {
			if nfoPath != "" {
				_ = setDateAdded(r.deps.DB, "media", item.mediaID, metadata.SidecarDateAdded(nfoPath))
			}
			nfoPath = ""
		}
		if item.locked {
			continue
		}
		if mediatype.IsAlbum(item.mediaType) {
			dir := metadata.AlbumDirForTrack(item.path)
			if nfoPath != "" && r.applyAlbumNFO(ctx, library, item.mediaID, musicAlbumUnit{dir: dir}, false) {
				imported++
			}
			apply.ApplyLocalArtwork(item.mediaID, dir, item.artworkSince(metadata.DiscoverArtwork(dir)))
			continue
		}
		dir := filepath.Dir(item.path)
		var art *metadata.LocalArtwork
		var local *metadata.TitleDetails
		var movie *metadata.MovieDetails
		var series *metadata.TVDetails
		if mediatype.IsSeries(item.mediaType) {
			dir = item.path
			series, art, err = metadata.LoadLocalTVMetadata(dir)
			if series != nil {
				local = &series.TitleDetails
			}
		} else {
			movie, art, err = metadata.LoadLocalMovieMetadata(dir, item.path)
			if movie != nil {
				local = &movie.TitleDetails
			}
		}
		if err != nil {
			logf.Warnf("Could not read metadata for %s: %v", item.title, err)
			continue
		}
		if nfoPath == "" {
			local = nil
		}
		if local != nil {
			tagged := metadata.SourceIDs(item.path, series != nil)
			if _, compatible := local.ReconcileSidecar(item.stored, tagged); !compatible {
				logf.Warnf("Skipped conflicting NFO for %s", item.title)
				continue
			}
			if strings.TrimSpace(local.Title) == "" {
				local.Title = item.title
			}
			if series != nil {
				err = apply.ApplyTVDetails(item.mediaID, item.path, series, "")
			} else {
				err = apply.ApplyMovieDetails(item.mediaID, item.path, movie, "")
			}
			if err != nil {
				logf.Warnf("Could not import %s: %v", item.title, err)
				continue
			}
			imported++
		}
		apply.ApplyLocalArtwork(item.mediaID, dir, item.artworkSince(art))
		if local != nil && (local.Locked || r.mediaMetadataComplete(item.mediaID)) {
			r.MarkMetadataAttempt(item.mediaID, nil)
		}
	}
	if imported > 0 {
		logf.Infof("Imported %d edited NFO files", imported)
	}
}

func (r *Scanner) refreshSeasonDates(ctx context.Context, mediaID uuid.UUID) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT ts.id, COALESCE(ts.folder_path, '')
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		WHERE tv.media_id = $1`, mediaID)
	if err != nil {
		return
	}
	folders := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var folder string
		if rows.Scan(&id, &folder) == nil {
			folders[id] = folder
		}
	}
	_ = rows.Err()
	_ = rows.Close()
	for id, folder := range folders {
		if dir := mediapath.Resolve(r.deps.Config.MediaPath, folder); dir != "" {
			_ = setDateAdded(r.deps.DB, "tv_seasons", id, metadata.SidecarDateAdded(filepath.Join(dir, "season.nfo")))
		}
	}
}

// Saves every sidecar of a library from the catalog, so files written before an element existed gain it. Nothing another tool keeps in a file is touched
func (r *Scanner) rewriteLibrarySidecars(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	settings := r.deps.MetadataSettingsForLibrary(library)
	if !settings.WriteNFO {
		logf.Infof("This library does not save NFO files, so there is nothing to rewrite")
		return nil
	}
	titles, err := r.librarySidecarTitles(ctx, library)
	if err != nil {
		return fmt.Errorf("failed to list titles: %w", err)
	}
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	written, failed := 0, 0
	fail := func(what string, err error) {
		if failed++; failed <= 3 {
			logf.Warnf("Could not save the NFO file of %s: %v", what, err)
		}
	}
	for i, title := range titles {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil {
			report((i*100)/len(titles), title.title)
		}
		switch {
		case mediatype.IsAlbum(title.mediaType):
			err = metadata.WriteAlbumNFOFromDB(ctx, r.deps.DB, title.mediaID, title.path, metadata.ArtworkPaths{}, metadata.FillNFO)
		default:
			err = metadata.WriteTitleNFOFromDB(ctx, r.deps.DB, title.mediaID, title.path, metadata.ArtworkPaths{}, metadata.FillNFO)
		}
		if err != nil {
			fail(title.title, err)
			continue
		}
		written++
		if mediatype.IsSeries(title.mediaType) {
			if err := apply.WriteSeasonSidecars(title.mediaID, title.path); err != nil {
				fail(title.title, err)
			}
			r.rewriteEpisodeSidecars(ctx, title.mediaID)
		}
	}
	for _, warning := range apply.Warnings {
		logf.Warnf("%s", warning)
	}
	r.syncArtistSidecars(ctx, library, logf)
	if failed > 3 {
		logf.Warnf("%d more NFO files could not be saved", failed-3)
	}
	logf.Infof("Saved the NFO files of %d titles", written)
	return ctx.Err()
}

// One sidecar describes every episode of its file, so each file is written once
func (r *Scanner) rewriteEpisodeSidecars(ctx context.Context, mediaID uuid.UUID) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT te.id, te.media_file_id
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tv ON ts.series_id = tv.id
		WHERE tv.media_id = $1 AND te.media_file_id IS NOT NULL
		ORDER BY ts.season_number, te.episode_number`, mediaID)
	if err != nil {
		return
	}
	var episodes []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for rows.Next() {
		var episodeID, fileID uuid.UUID
		if rows.Scan(&episodeID, &fileID) == nil && !seen[fileID] {
			seen[fileID] = true
			episodes = append(episodes, episodeID)
		}
	}
	_ = rows.Err()
	_ = rows.Close()
	for _, episodeID := range episodes {
		if ctx.Err() != nil {
			return
		}
		r.deps.WriteEpisodeNFOFromDB(episodeID)
	}
}

func (r *Scanner) backfillAlbumBackdrops(ctx context.Context, library *models.Library, logf jobLogger) {
	rows, err := r.deps.DB.Query(`
		SELECT m.id, COALESCE(m.album_artist, ''), m.media_type, (
			SELECT mf.file_path FROM media_files mf
			WHERE mf.media_id = m.id ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
		)
		FROM media m
		WHERE m.library_id = $1 AND m.media_type IN `+mediatype.AudioSQL+`
		  AND COALESCE(m.backdrop_url, '') = ''
		ORDER BY m.album_artist
	`, library.ID)
	if err != nil {
		logf.Errorf("Failed to query albums for backdrop backfill: %v", err)
		return
	}
	defer rows.Close()

	type backdropItem struct {
		mediaID   uuid.UUID
		artist    string
		mediaType string
		filePath  sql.NullString
	}
	var items []backdropItem
	for rows.Next() {
		var item backdropItem
		if err := rows.Scan(&item.mediaID, &item.artist, &item.mediaType, &item.filePath); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, item)
	}
	if rows.Err() != nil || len(items) == 0 {
		return
	}

	fanartAllowed := LibraryMetadataLookupsEnabled(library)
	settings := r.deps.MetadataSettingsForLibrary(library)
	fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	filled := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, item.filePath.String)
		if fullPath == "" {
			continue
		}
		mediaDir := filepath.Dir(fullPath)
		if art := metadata.DiscoverArtwork(mediaDir); art.BackdropPath != "" {
			if url := r.deps.AssetURLFromPath(mediaDir, art.BackdropPath); url != nil {
				_, _ = r.deps.DB.Exec(`UPDATE media SET backdrop_url = $1, updated_at = NOW() WHERE id = $2`, *url, item.mediaID)
				filled++
				continue
			}
		}
		if fanartAllowed && item.mediaType == "music" && item.artist != "" {
			if details, _ := fetcher.ArtistDetails(item.artist); details != nil && details.Fanart != nil {
				if _, err := apply.DownloadAndSetBackdrop(item.mediaID, mediaDir, fullPath, details.Fanart); err == nil {
					filled++
					continue
				}
			}
		}
		if apply.EnsureAlbumBackdrop(item.mediaID, mediaDir, fullPath, "", false) {
			filled++
		}
	}
	if filled > 0 {
		logf.Infof("Filled backdrops for %d albums", filled)
	}
	if fanartAllowed && library.LibraryType == "music" {
		r.fillLibraryArtists(ctx, library, fetcher, settings.ProviderLanguage, logf)
	}
}

// Covers artists with no row, a row in another language, or a lookup that found nothing over a month ago. The fetcher memoizes per artist
func (r *Scanner) fillLibraryArtists(ctx context.Context, library *models.Library, fetcher *metadata.MetadataFetcher, language string, logf jobLogger) {
	rows, err := r.deps.DB.Query(`
		SELECT DISTINCT m.album_artist
		FROM media m
		LEFT JOIN artists a ON a.name_key = `+database.SQLDialect().Fold("m.album_artist")+`
		WHERE m.library_id = $1 AND m.media_type = 'music' AND COALESCE(m.album_artist, '') <> ''
		  AND (a.name_key IS NULL OR a.lookup_language <> $3 OR (a.biography = '' AND a.fetched_at < $2))
		ORDER BY m.album_artist`, library.ID, time.Now().Add(-30*24*time.Hour), language)
	if err != nil {
		logf.Warnf("Could not list artists for details: %v", err)
		return
	}
	var artists []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			artists = append(artists, name)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		logf.Warnf("Could not list artists for details: %v", err)
		return
	}
	sidecars := r.artistSidecars(library)
	stored, silent := 0, 0
	for _, name := range artists {
		if ctx.Err() != nil {
			return
		}
		if metadata.IsVariousArtists(name) {
			continue
		}
		if silent >= metadata.UnansweredLimit {
			if err := metadata.SyncArtistSidecars(ctx, r.deps.DB, name, sidecars); err != nil {
				logf.Warnf("Could not read the artist folder of %s: %v", name, err)
			}
			continue
		}
		details, err := fetcher.ArtistDetails(name)
		if err != nil {
			if silent++; silent == metadata.UnansweredLimit {
				logf.Warnf("The artist provider gives no answer, the remaining artists wait for the next run: %v", err)
			}
			if err := metadata.SyncArtistSidecars(ctx, r.deps.DB, name, sidecars); err != nil {
				logf.Warnf("Could not read the artist folder of %s: %v", name, err)
			}
			continue
		}
		silent = 0
		if err := metadata.StoreArtist(ctx, r.deps.DB, r.deps.Config.MetadataCachePath, name, language, details, sidecars); err != nil {
			logf.Warnf("Could not store the details of %s: %v", name, err)
			continue
		}
		stored++
	}
	if stored > 0 {
		logf.Infof("Stored the details of %d artists", stored)
	}
}

// Sidecars of an artist folder follow the settings of the library the job runs for
func (r *Scanner) artistSidecars(library *models.Library) metadata.ArtistSidecars {
	settings := r.deps.MetadataSettingsForLibrary(library)
	return metadata.ArtistSidecars{MediaRoot: r.deps.Config.MediaPath, PreferLocal: settings.PreferLocal, Write: settings.WriteNFO}
}

// Every album artist of a music library, without the collective credit that names no one
func (r *Scanner) libraryArtists(ctx context.Context, library *models.Library) ([]string, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT DISTINCT album_artist FROM media
		WHERE library_id = $1 AND media_type = 'music' AND COALESCE(album_artist, '') <> ''
		ORDER BY album_artist`, library.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var artists []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if !metadata.IsVariousArtists(name) {
			artists = append(artists, name)
		}
	}
	return artists, rows.Err()
}

// Reads artist.nfo and the portrait of every artist folder into the stored artists, and saves the sidecars back where the library writes them
func (r *Scanner) syncArtistSidecars(ctx context.Context, library *models.Library, logf jobLogger) {
	if library.LibraryType != "music" {
		return
	}
	artists, err := r.libraryArtists(ctx, library)
	if err != nil {
		logf.Warnf("Could not list artists for their NFO files: %v", err)
		return
	}
	sidecars := r.artistSidecars(library)
	failed := 0
	for _, name := range artists {
		if ctx.Err() != nil {
			return
		}
		if err := metadata.SyncArtistSidecars(ctx, r.deps.DB, name, sidecars); err != nil {
			if failed++; failed <= 3 {
				logf.Warnf("Could not bring the NFO file of %s up to date: %v", name, err)
			}
		}
	}
	if failed > 3 {
		logf.Warnf("%d more artist NFO files could not be brought up to date", failed-3)
	}
}

// Locked series are included since only gaps are filled, and with a non-zero attemptedBefore an episode asked for after it is skipped
func (r *Scanner) healIncompleteEpisodes(ctx context.Context, library *models.Library, logf jobLogger, attemptedBefore time.Time) {
	query := `
		SELECT tv.media_id, te.id, ts.season_number, te.episode_number, mf.file_path
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tv ON ts.series_id = tv.id
		JOIN media m ON tv.media_id = m.id
		JOIN media_files mf ON mf.id = te.media_file_id
		LEFT JOIN episode_metadata_attempts ea ON ea.episode_id = te.id
		WHERE m.library_id = $1
		  AND (m.tmdb_id IS NOT NULL OR m.tvdb_id IS NOT NULL)
		  AND (COALESCE(te.title, '') = '' OR COALESCE(te.overview, '') = '')`
	args := []any{library.ID}
	if !attemptedBefore.IsZero() {
		query += ` AND (ea.attempted_at IS NULL OR ea.attempted_at < $2)`
		args = append(args, attemptedBefore)
	}
	rows, err := r.deps.DB.Query(query+` ORDER BY tv.media_id, ts.season_number, te.episode_number`, args...)
	if err != nil {
		logf.Errorf("Failed to query incomplete episodes: %v", err)
		return
	}
	defer rows.Close()

	pendingBySeries := map[uuid.UUID][]pendingEpisodeFetch{}
	for rows.Next() {
		var seriesMediaID uuid.UUID
		var ep pendingEpisodeFetch
		var filePath string
		if err := rows.Scan(&seriesMediaID, &ep.episodeID, &ep.seasonNumber, &ep.episodeNumber, &filePath); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		ep.episodePath = mediapath.Resolve(r.deps.Config.MediaPath, filePath)
		if ep.episodePath == "" {
			continue
		}
		pendingBySeries[seriesMediaID] = append(pendingBySeries[seriesMediaID], ep)
	}
	if rows.Err() != nil {
		return
	}
	total := 0
	for seriesMediaID, pending := range pendingBySeries {
		if ctx.Err() != nil {
			return
		}
		r.fetchScannedEpisodeMetadata(ctx, library, seriesMediaID, pending)
		if ctx.Err() != nil {
			return
		}
		if err := r.stampEpisodeAttempts(ctx, pending); err != nil {
			logf.Warnf("Could not record the episode lookups, the next scan asks again: %v", err)
		}
		total += len(pending)
	}
	if total > 0 {
		logf.Infof("Fetched metadata for %d incomplete episodes", total)
	}
}

func (r *Scanner) stampEpisodeAttempts(ctx context.Context, pending []pendingEpisodeFetch) error {
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, ep := range pending {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO episode_metadata_attempts (episode_id, attempted_at) VALUES ($1, NOW())
			ON CONFLICT (episode_id) DO UPDATE SET attempted_at = excluded.attempted_at`, ep.episodeID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *Scanner) refreshLocalEpisodeMetadata(ctx context.Context, library *models.Library, logf jobLogger) {
	rows, err := r.deps.DB.Query(`
		SELECT te.id, COALESCE(mf.file_path, ''), m.title, te.episode_number
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tv ON ts.series_id = tv.id
		JOIN media m ON tv.media_id = m.id
		LEFT JOIN media_files mf ON mf.id = te.media_file_id
		WHERE m.library_id = $1
		  AND m.metadata_locked = FALSE
	`, library.ID)
	if err != nil {
		logf.Errorf("Failed to query episodes for local refresh: %v", err)
		return
	}
	defer rows.Close()

	type episodeRef struct {
		id          uuid.UUID
		filePath    string
		seriesTitle string
		number      int
	}
	var episodes []episodeRef
	for rows.Next() {
		var ref episodeRef
		if err := rows.Scan(&ref.id, &ref.filePath, &ref.seriesTitle, &ref.number); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		if ref.filePath != "" {
			episodes = append(episodes, ref)
		}
	}
	if err := rows.Err(); err != nil {
		logf.Errorf("Failed to query episodes for local refresh: %v", err)
		return
	}

	updated := 0
	for _, ref := range episodes {
		if ctx.Err() != nil {
			return
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, ref.filePath)
		if fullPath == "" {
			continue
		}
		nfoPath := strings.TrimSuffix(fullPath, filepath.Ext(fullPath)) + ".nfo"
		metas, _ := metadata.ReadEpisodeNFO(nfoPath)
		meta := episodeDocFor(metas, ref.number)
		if meta == nil {
			continue
		}
		title := metadata.SanitizeEpisodeTitle(ref.seriesTitle, meta.Title)
		result, err := r.deps.DB.Exec(`
			UPDATE tv_episodes
			SET title = CASE WHEN $2 <> '' THEN $2 ELSE title END,
			    overview = CASE WHEN $3 <> '' THEN $3 ELSE overview END,
			    air_date = COALESCE($4, air_date),
			    duration_minutes = CASE WHEN $5 > 0 THEN $5 ELSE duration_minutes END,
			    updated_at = NOW()
			WHERE id = $1
			  AND (COALESCE(title, '') <> CASE WHEN $2 <> '' THEN $2 ELSE COALESCE(title, '') END
			    OR COALESCE(overview, '') <> CASE WHEN $3 <> '' THEN $3 ELSE COALESCE(overview, '') END
			    OR ($4 IS NOT NULL AND air_date IS DISTINCT FROM $4)
			    OR ($5 > 0 AND duration_minutes IS DISTINCT FROM $5))
		`, ref.id, title, firstNonEmpty(meta.Plot, ""), metadata.ParseReleaseDate(meta.Aired), parseIntSafe(meta.Runtime))
		if err != nil {
			continue
		}
		_ = setDateAdded(r.deps.DB, "tv_episodes", ref.id, meta.DateAdded)
		if n, _ := result.RowsAffected(); n > 0 {
			updated++
		}
	}
	logf.Infof("Local NFO refresh complete: %d episodes updated", updated)
}

const refreshSkippedMessage = "Metadata refresh skipped: no external providers configured"

// Which of the two provider ids is filled depends on the item, so the fetch closure decides what to do with them
type refreshItem struct {
	mediaID uuid.UUID
	title   string
	path    string
	tmdbID  sql.NullInt64
	tvdbID  sql.NullInt64
}

// Films stored in parts have one media_files row per part, so a join would refetch the same title once per part
var filmRefreshQuery = `
	SELECT m.id, m.title, COALESCE((
		SELECT mf.file_path FROM media_files mf
		WHERE mf.media_id = m.id ORDER BY ` + mediatype.PartOrderBy("mf") + ` LIMIT 1
	), ''), m.tmdb_id, m.tvdb_id
	FROM media m
	WHERE m.library_id = $1 AND m.media_type IN ` + mediatype.FilmSQL + `
	  AND m.metadata_locked = FALSE
	ORDER BY m.created_at
`

var seriesRefreshQuery = `
	SELECT m.id, m.title, ts.root_path, m.tmdb_id, m.tvdb_id
	FROM media m
	JOIN tv_series ts ON ts.media_id = m.id
	WHERE m.library_id = $1 AND m.media_type IN ` + mediatype.SeriesSQL + `
	  AND m.metadata_locked = FALSE
	ORDER BY m.created_at
`

func (r *Scanner) refreshLibraryItems(ctx context.Context, library *models.Library, noun, query string, logf jobLogger, report progressReporter, fetch func(item refreshItem, fullPath string) error) error {
	if !hasRemoteProvider(r.deps.MetadataSettingsForLibrary(library)) {
		logf.Infof(refreshSkippedMessage)
		return nil
	}

	rows, err := r.deps.DB.Query(query, library.ID)
	if err != nil {
		return fmt.Errorf("failed to query %s: %w", noun, err)
	}
	defer rows.Close()

	var items []refreshItem
	for rows.Next() {
		var item refreshItem
		if err := rows.Scan(&item.mediaID, &item.title, &item.path, &item.tmdbID, &item.tvdbID); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to query %s: %w", noun, err)
	}

	total := len(items)
	refreshed := 0
	var busy int64
	pauses := &providerWait{left: providerWaitBudget}
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil && total > 0 {
			report((i*100)/total, item.title)
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, item.path)
		if fullPath == "" {
			logf.Debugf("Skipping %s: path not found", item.title)
			continue
		}
		logf.Debugf("Refreshing metadata for: %s", item.title)
		if err := pauses.ask(ctx, logf, func() error { return fetch(item, fullPath) }); err != nil {
			if logFetchMiss(logf, item.title, err) {
				busy++
			}
			continue
		}
		refreshed++
	}

	logf.Infof("Metadata refresh complete: %d %s refreshed, %d skipped or failed", refreshed, noun, total-refreshed)
	logBusyProviders(logf, busy)
	return ctx.Err()
}

func (r *Scanner) refreshGenericLibraryMetadata(ctx context.Context, library *models.Library, useStoredIDs bool, logf jobLogger, report progressReporter) error {
	noun := "movies"
	if strings.EqualFold(library.LibraryType, "documentary") {
		noun = "documentaries"
	}
	return r.refreshLibraryItems(ctx, library, noun, filmRefreshQuery, logf, report, func(item refreshItem, fullPath string) error {
		if useStoredIDs && item.tmdbID.Valid {
			return r.fetchAndApplyMovieMetadataByID(ctx, library, item.mediaID, fullPath, item.tmdbID.Int64)
		}
		if !useStoredIDs {
			item.title = SourceTitle(library, fullPath, "movie")
		}
		return r.FetchAndApplyMovieMetadata(ctx, library, item.mediaID, fullPath, item.title, true, !useStoredIDs)
	})
}

func (r *Scanner) refreshTVLibraryMetadata(ctx context.Context, library *models.Library, useStoredIDs bool, logf jobLogger, report progressReporter) error {
	return r.refreshLibraryItems(ctx, library, "TV series", seriesRefreshQuery, logf, report, func(item refreshItem, fullPath string) error {
		var err error
		if useStoredIDs && (item.tmdbID.Valid || item.tvdbID.Valid) {
			err = r.fetchAndApplyTVMetadataByID(ctx, library, item.mediaID, fullPath, item.tmdbID, item.tvdbID)
		} else {
			if !useStoredIDs {
				item.title = SourceTitle(library, fullPath, "tv_series")
			}
			err = r.FetchAndApplyTVMetadata(ctx, library, item.mediaID, fullPath, item.title, true, !useStoredIDs)
		}
		if err != nil {
			return err
		}
		r.resetSeriesEpisodes(ctx, library, item.mediaID, item.title, false, logf)
		return nil
	})
}

func (r *Scanner) runSeriesEpisodeRefreshJob(ctx context.Context, job *models.LibraryJob, logf jobLogger, report progressReporter) error {
	library, err := r.deps.LoadLibrary(job.LibraryID)
	if err != nil {
		return err
	}
	rawID, _ := job.Payload["media_id"].(string)
	mediaID, err := uuid.Parse(rawID)
	if err != nil {
		return fmt.Errorf("invalid media_id payload")
	}
	var title string
	if err := r.deps.DB.QueryRow(`SELECT title FROM media WHERE id = $1`, mediaID).Scan(&title); err != nil {
		return fmt.Errorf("series not found")
	}
	if report != nil {
		report(0, title)
	}
	logf.Debugf("Refreshing episodes for: %s", title)
	r.resetSeriesEpisodes(ctx, library, mediaID, title, true, logf)
	return ctx.Err()
}

// Overwrites title, overview and air date of every episode from the provider and rewrites the episode NFOs
func (r *Scanner) resetSeriesEpisodes(ctx context.Context, library *models.Library, seriesMediaID uuid.UUID, seriesTitle string, force bool, logf jobLogger) {
	var locked bool
	if err := r.deps.DB.QueryRow(`SELECT metadata_locked FROM media WHERE id = $1`, seriesMediaID).Scan(&locked); err != nil || (locked && !force) {
		return
	}
	settings := r.deps.MetadataSettingsForLibrary(library)
	if !hasRemoteProvider(settings) {
		return
	}
	seriesID, ok := r.resolveSeriesTMDBID(ctx, seriesMediaID, settings)
	if !ok {
		return
	}

	rows, err := r.deps.DB.Query(`
		SELECT te.id, ts.season_number, te.episode_number, COALESCE(mf.file_path, '')
		FROM tv_episodes te
		JOIN tv_seasons ts ON te.season_id = ts.id
		JOIN tv_series tv ON ts.series_id = tv.id
		LEFT JOIN media_files mf ON mf.id = te.media_file_id
		WHERE tv.media_id = $1
		ORDER BY ts.season_number, te.episode_number
	`, seriesMediaID)
	if err != nil {
		return
	}
	defer rows.Close()

	type episodeRef struct {
		id            uuid.UUID
		seasonNumber  int
		episodeNumber int
		filePath      string
	}
	var episodes []episodeRef
	for rows.Next() {
		var ref episodeRef
		if err := rows.Scan(&ref.id, &ref.seasonNumber, &ref.episodeNumber, &ref.filePath); err != nil {
			r.deps.LogDebug("refresh: skipped a row that failed to scan: %v", err)
			continue
		}
		episodes = append(episodes, ref)
	}
	if rows.Err() != nil {
		return
	}

	fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	updated := 0
	for _, ep := range episodes {
		if ctx.Err() != nil {
			return
		}
		details, err := fetcher.FetchEpisodeMetadata(seriesID, ep.seasonNumber, ep.episodeNumber)
		if err != nil {
			continue
		}
		fullPath := mediapath.Resolve(r.deps.Config.MediaPath, ep.filePath)
		if fullPath == "" {
			continue
		}
		if err := apply.ApplyEpisodeDetails(ep.id, fullPath, details, metadata.ReplaceEpisodeDetails); err != nil {
			continue
		}
		updated++
	}
	if updated > 0 {
		logf.Infof("Refetched %d episodes for %s", updated, seriesTitle)
	}
}
