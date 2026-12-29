// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scan-time metadata plumbing for the fetch worker pool, known-file preloading, attempt tracking and album and episode fetches

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

const metadataFetchWorkers = 3
const metadataRetryBackoff = 7 * 24 * time.Hour
const metaFetchQueueDepth = 256

type metaFetchPool struct {
	ctx      context.Context
	tasks    chan func()
	wg       sync.WaitGroup
	logf     jobLogger
	closeOne sync.Once
}

// Tasks queued before a cancellation are drained without running, so wait returns once the in-flight ones notice
func newMetaFetchPool(ctx context.Context, logf jobLogger) *metaFetchPool {
	p := &metaFetchPool{ctx: ctx, tasks: make(chan func(), metaFetchQueueDepth), logf: logf}
	for range metadataFetchWorkers {
		p.wg.Go(func() {
			for task := range p.tasks {
				p.run(task)
			}
		})
	}
	return p
}

func (p *metaFetchPool) run(task func()) {
	if p.ctx.Err() != nil {
		return
	}
	defer func() {
		if rec := recover(); rec != nil && p.logf != nil {
			p.logf.Errorf("Metadata fetch worker panic: %v", rec)
		}
	}()
	task()
}

func (p *metaFetchPool) submit(task func()) {
	p.tasks <- task
}

func (p *metaFetchPool) wait() {
	p.closeOne.Do(func() { close(p.tasks) })
	p.wg.Wait()
}

// How long one pass may wait for providers that refuse requests, and how often it asks about one item
const (
	providerWaitBudget = 10 * time.Minute
	providerAsks       = 3
)

// Shared by the workers of one pass, so waiting for the same pause is paid once
type providerWait struct {
	mu    sync.Mutex
	left  time.Duration
	until time.Time
}

// False without waiting when the pause exceeds what is left, and false when ctx ends first
func (w *providerWait) wait(ctx context.Context, logf jobLogger, pause time.Duration) bool {
	now := time.Now()
	w.mu.Lock()
	if end := now.Add(pause); end.After(w.until) {
		extra := min(pause, end.Sub(w.until))
		if extra > w.left {
			w.mu.Unlock()
			return false
		}
		w.left -= extra
		w.until = end
		if extra >= time.Second {
			logf.Infof("Metadata lookups wait %s, a provider is refusing requests", pause.Round(time.Second))
		}
	}
	w.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// Asks again after each pause a provider names, up to providerAsks times, and answers the last error
func (w *providerWait) ask(ctx context.Context, logf jobLogger, fetch func() error) error {
	err := fetch()
	for asked := 1; asked < providerAsks && errors.Is(err, metadata.ErrProviderBusy) && w.wait(ctx, logf, metadata.BusyPause(err)); asked++ {
		err = fetch()
	}
	return err
}

type knownMediaFile struct {
	id           uuid.UUID
	mediaID      uuid.UUID
	fileSize     sql.NullInt64
	mtime        sql.NullInt64
	artist       sql.NullString
	lyricsProbed bool
	genresRead   bool
	isrcRead     bool
	hasEpisode   bool
	probed       bool
	unreadable   bool
	created      sql.NullTime
	laterPart    bool
	missing      bool
	fingerprint  sql.NullString
	stills       []string
}

func (kf knownMediaFile) unchanged(size, mtime int64) bool {
	return kf.fileSize.Valid && kf.mtime.Valid && kf.fileSize.Int64 == size && kf.mtime.Int64 == mtime
}

// NULL tag columns mean the file still needs a metadata read
func (kf knownMediaFile) tagsScanned() bool {
	return kf.artist.Valid && kf.genresRead && kf.isrcRead
}

// Reports whether a known file is unchanged, and otherwise persists the new size and mtime
func syncKnownFileStat(db sqlExecer, kf knownMediaFile, size, mtime int64) (bool, error) {
	if kf.unchanged(size, mtime) {
		return true, nil
	}
	_, err := db.Exec(`
		UPDATE media_files SET file_size = $2, mtime = $3 WHERE id = $1
	`, kf.id, size, mtime)
	return false, err
}

// One query for the whole library, so scans check existence, size and mtime without per-file SELECTs
func (r *Scanner) loadKnownFiles(libraryID uuid.UUID) map[string]knownMediaFile {
	known := map[string]knownMediaFile{}
	rows, err := r.deps.DB.Query(`
		SELECT mf.id, mf.media_id, mf.file_path, mf.file_size, mf.mtime, mf.artist,
		       mf.lyrics IS NOT NULL, mf.genres IS NOT NULL, mf.isrc IS NOT NULL,
		       EXISTS (SELECT 1 FROM tv_episodes te WHERE te.media_file_id = mf.id),
		       p.media_file_id IS NOT NULL, COALESCE(p.unreadable, FALSE), mf.created_at,
		       mf.missing_since IS NOT NULL, fp.fingerprint
		FROM media_files mf
		LEFT JOIN media_file_probes p ON p.media_file_id = mf.id AND p.file_size = mf.file_size AND p.mtime = mf.mtime
		LEFT JOIN media_file_fingerprints fp ON fp.media_file_id = mf.id AND fp.file_size = mf.file_size AND fp.mtime_ns / 1000000000 = mf.mtime
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1
	`, libraryID)
	if err != nil {
		r.deps.LogDebug("scan: failed to preload media files: %v", err)
		return known
	}
	defer rows.Close()
	paths := map[uuid.UUID]string{}
	for rows.Next() {
		var kf knownMediaFile
		var path string
		if err := rows.Scan(&kf.id, &kf.mediaID, &path, &kf.fileSize, &kf.mtime, &kf.artist, &kf.lyricsProbed, &kf.genresRead, &kf.isrcRead, &kf.hasEpisode, &kf.probed, &kf.unreadable, &kf.created, &kf.missing, &kf.fingerprint); err != nil {
			r.deps.LogDebug("scan: skipped a row that failed to scan: %v", err)
			continue
		}
		known[path] = kf
		paths[kf.id] = path
	}
	if err := rows.Err(); err != nil {
		r.deps.LogDebug("scan: failed to preload media files: %v", err)
	}
	r.loadKnownStills(libraryID, known, paths)
	return known
}

func (r *Scanner) loadKnownStills(libraryID uuid.UUID, known map[string]knownMediaFile, paths map[uuid.UUID]string) {
	rows, err := r.deps.DB.Query(`
		SELECT te.media_file_id, te.still_url
		FROM tv_episodes te
		JOIN media_files mf ON mf.id = te.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND te.still_url IS NOT NULL AND te.still_url <> ''
	`, libraryID)
	if err != nil {
		r.deps.LogDebug("scan: failed to preload episode stills: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var fileID uuid.UUID
		var still string
		if err := rows.Scan(&fileID, &still); err != nil {
			continue
		}
		if path, ok := paths[fileID]; ok {
			kf := known[path]
			kf.stills = append(kf.stills, still)
			known[path] = kf
		}
	}
	_ = rows.Err()
}

// Music albums have no overview to speak of, their genres stand in for it
const MetadataOverviewSatisfiedSQL = "((overview IS NOT NULL AND overview != '')" +
	" OR media_type IN " + mediatype.DocumentarySQL +
	" OR (media_type = 'music' AND EXISTS (SELECT 1 FROM media_genres mg WHERE mg.media_id = media.id))" +
	" OR (media_type = 'audiobook' AND ((audible_asin IS NOT NULL AND audible_asin != '') OR (storytel_id IS NOT NULL AND storytel_id != ''))))"

const MetadataPosterSatisfiedSQL = "poster_url IS NOT NULL AND poster_url != ''"

// Music albums also need a provider id, or a folder cover and tag genres would hide an unseen album from the refresh
var MetadataMatchedSQL = "(" + MetadataOverviewSatisfiedSQL + " AND " + MetadataPosterSatisfiedSQL +
	" AND (media_type <> 'music' OR " + metadata.AlbumHasIDSQL + "))"

const titleIdentifiedSQL = `(tmdb_id IS NOT NULL OR tvdb_id IS NOT NULL OR (imdb_id IS NOT NULL AND imdb_id != ''))`

func (r *Scanner) mediaMetadataComplete(mediaID uuid.UUID) bool {
	var complete bool
	err := r.deps.DB.QueryRow(`
		SELECT `+titleIdentifiedSQL+`
		   AND `+MetadataOverviewSatisfiedSQL+`
		   AND (`+MetadataPosterSatisfiedSQL+`)
		FROM media WHERE id = $1
	`, mediaID).Scan(&complete)
	return err == nil && complete
}

// Albums are identified by the music and audiobook catalog ids instead of the movie and TV ones
func (r *Scanner) albumMetadataComplete(mediaID uuid.UUID) bool {
	var complete bool
	err := r.deps.DB.QueryRow(`
		SELECT `+metadata.AlbumHasIDSQL+`
		   AND `+MetadataOverviewSatisfiedSQL+`
		   AND (`+MetadataPosterSatisfiedSQL+`)
		FROM media WHERE id = $1
	`, mediaID).Scan(&complete)
	return err == nil && complete
}

func (r *Scanner) mediaMetadataLocked(mediaID uuid.UUID) bool {
	var locked bool
	err := r.deps.DB.QueryRow(`SELECT metadata_locked FROM media WHERE id = $1`, mediaID).Scan(&locked)
	return err == nil && locked
}

func (r *Scanner) MarkMetadataAttempt(mediaID uuid.UUID, fetchErr error) {
	_, _ = r.deps.DB.Exec(`
		UPDATE media
		SET metadata_status = CASE
		        WHEN metadata_locked THEN 'matched'
		        WHEN $2 THEN 'unmatched'
		        WHEN `+MetadataMatchedSQL+` THEN 'matched'
		        ELSE 'partial'
		    END,
		    metadata_attempted_at = NOW()
		WHERE id = $1
	`, mediaID, fetchErr != nil)
}

var errMetadataSkip = errors.New("metadata fetch skipped")
var errNoMediaPath = errors.New("no file path")

// Cancelled fetches are no attempt, so they leave no mark that would push the item into the retry backoff
func (r *Scanner) runMetadataFetch(ctx context.Context, mediaID uuid.UUID, library *models.Library, reidentify bool, fn func(settings models.MetadataSettings, apply metadata.ApplyContext) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.mediaMetadataLocked(mediaID) {
		return nil
	}
	settings := r.deps.MetadataSettingsForLibrary(library)
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	apply.NewIdentity = reidentify
	apply.RespectLock = true
	err := fn(settings, apply)
	if reidentify && err != nil {
		// Failed replacements keep both the identity and its review status
		return err
	}
	if errors.Is(err, errMetadataSkip) {
		return nil
	}
	if err != nil && ctx.Err() != nil {
		return err
	}
	// Busy providers decided nothing, so the item keeps its grade and attempt time for the next pass
	if errors.Is(err, metadata.ErrProviderBusy) {
		return err
	}
	r.MarkMetadataAttempt(mediaID, err)
	if err == nil && ctx.Err() == nil && r.deps.EnrichMatchedMedia != nil {
		if enrichErr := r.deps.EnrichMatchedMedia(ctx, mediaID); enrichErr != nil {
			r.deps.LogDebug("post-match enrichment for %s: %v", mediaID, enrichErr)
		}
	}
	return err
}

// Logs why a fetch left an item without a match and reports whether a busy provider was the reason
func logFetchMiss(logf jobLogger, title string, err error) bool {
	switch {
	case errors.Is(err, metadata.ErrProviderBusy):
		logf.Debugf("%s is left for the next refresh, a provider is busy: %v", title, err)
		return true
	case errors.Is(err, metadata.ErrStoredIdentityWrong):
		logf.Infof("Removed the wrong catalog match of %s: %v", title, err)
	default:
		logf.Debugf("No match for %s: %v", title, err)
	}
	return false
}

func logBusyProviders(logf jobLogger, left int64) {
	if left > 0 {
		logf.Warnf("%d items are left for the next refresh because a metadata provider was busy", left)
	}
}

func fetchSettings(library *models.Library, settings models.MetadataSettings, force bool) (models.MetadataSettings, bool) {
	if (force && !libraryWithoutProviders(library)) || LibraryMetadataLookupsEnabled(library) {
		return settings, false
	}
	settings.ProviderPriority = []string{"local"}
	return settings, true
}

func hasRemoteProvider(settings models.MetadataSettings) bool {
	for _, provider := range settings.ProviderPriority {
		if provider != "local" {
			return true
		}
	}
	return false
}

// Stops directory walks from treating a root folder as an artist name
func (r *Scanner) libraryRootSet(library *models.Library) map[string]bool {
	roots := map[string]bool{}
	for _, libraryPath := range library.Paths {
		if resolved := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path); resolved != "" {
			roots[filepath.Clean(resolved)] = true
		}
	}
	if r.deps.Config.MediaPath != "" {
		roots[filepath.Clean(r.deps.Config.MediaPath)] = true
	}
	return roots
}

// Empty when the parent is a library root or unusable
func artistDirHint(albumDir string, roots map[string]bool) string {
	parent := filepath.Clean(filepath.Dir(albumDir))
	if roots[parent] || roots[filepath.Clean(albumDir)] {
		return ""
	}
	base := strings.TrimSpace(filepath.Base(parent))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base
}

func (r *Scanner) buildAlbumQuery(ctx context.Context, library *models.Library, mediaID uuid.UUID, trackPath string, reidentify bool) (metadata.AlbumQuery, error) {
	dir := metadata.AlbumDirForTrack(trackPath)
	folder := filepath.Base(dir)
	album, year := metadata.ParseAlbumFolderName(folder)
	q := metadata.AlbumQuery{LocalAlbum: album, Year: year}
	if reidentify {
		q.Kind = mapLibraryMediaType(strings.ToLower(library.LibraryType))
		q.Album = album
		artist, err := r.trackArtistsCredit(ctx, mediaID)
		if err != nil {
			return q, err
		}
		q.Artist = artist
	} else {
		var releaseDate sql.NullTime
		var bookNumber sql.NullFloat64
		if err := r.deps.DB.QueryRowContext(ctx, `
			SELECT title, COALESCE(album_artist, ''), release_date, media_type, COALESCE(book_series, ''), book_number
			FROM media WHERE id = $1
		`, mediaID).Scan(&q.Album, &q.Artist, &releaseDate, &q.Kind, &q.Series, &bookNumber); err != nil {
			return q, err
		}
		if bookNumber.Valid {
			q.Number = int(bookNumber.Float64)
		}
		if releaseDate.Valid && q.Kind != "audiobook" {
			y := releaseDate.Time.Year()
			q.Year = &y
		}
		if q.Album == folder {
			q.Album = album
		}
	}
	// Catalog titles can lose the episode number that the folder still carries
	if q.Kind == "audiobook" && (reidentify || q.Series != "") && q.Number == 0 {
		q.Number = metadata.AudiobookEpisodeNumber(album)
	}
	if q.Artist == "" {
		q.Artist = artistDirHint(dir, r.libraryRootSet(library))
	}
	q.Artist = metadata.NormalizeAlbumArtist(q.Artist)
	return q, nil
}

func (r *Scanner) FetchAndApplyAlbumMetadata(ctx context.Context, library *models.Library, mediaID uuid.UUID, mediaPath string, force, reidentify bool) error {
	return r.runMetadataFetch(ctx, mediaID, library, reidentify, func(settings models.MetadataSettings, apply metadata.ApplyContext) error {
		// No catalog entry describes a folder that holds several releases worth of loose tracks
		if r.albumDirHoldsAlbums(ctx, metadata.AlbumDirForTrack(mediaPath)) {
			return errMetadataSkip
		}
		if len(settings.ProviderPriority) == 0 {
			return errors.New("no metadata providers configured")
		}
		if !force && r.albumMetadataComplete(mediaID) {
			return errMetadataSkip
		}
		// Lookups switched off must hold on the retry and review paths too, or an album still reaches MusicBrainz
		settings, localOnly := fetchSettings(library, settings, force)
		if localOnly || !hasRemoteProvider(settings) {
			return errMetadataSkip
		}
		query, err := r.buildAlbumQuery(ctx, library, mediaID, mediaPath, reidentify)
		if err != nil {
			return err
		}
		var stored metadata.StoredAlbumIDs
		if !reidentify {
			stored, err = metadata.LoadStoredAlbumIDs(r.deps.DB, mediaID)
			if err != nil {
				return err
			}
		}
		hintYear := 0
		if query.Year != nil {
			hintYear = *query.Year
		}
		r.deps.LogDebug("album search: media=%s kind=%s artist=%q album=%q year=%d", mediaID, query.Kind, query.Artist, query.Album, hintYear)

		fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
		if len(fetcher.AlbumProviderOrder(query.Kind)) == 0 {
			return errMetadataSkip
		}
		details, provider, err := fetcher.FetchAlbumMetadata(query, stored)
		if !reidentify && errors.Is(err, metadata.ErrStoredIdentityWrong) {
			if resetErr := r.resetAlbumIdentity(ctx, library, mediaID, mediaPath, true); resetErr != nil {
				return fmt.Errorf("%w, and the album was not reset: %v", err, resetErr)
			}
		}
		if err != nil {
			r.deps.LogDebug("Failed to fetch album metadata for %s: %v", query.Album, err)
			return err
		}

		// Another book than the stored one replaces that identity whole, with its ids, genres and facts
		if len(stored) > 0 && stored[provider] != details.ID {
			apply.NewIdentity = true
		}
		if err := apply.ApplyAlbumDetails(mediaID, mediaPath, details, provider, force); err != nil {
			r.deps.LogDebug("Failed to apply album metadata for %s: %v", query.Album, err)
			return err
		}
		return nil
	})
}

type pendingEpisodeFetch struct {
	episodeID     uuid.UUID
	seasonNumber  int
	episodeNumber int
	episodePath   string
}

func (r *Scanner) fetchScannedEpisodeMetadata(ctx context.Context, library *models.Library, seriesMediaID uuid.UUID, pending []pendingEpisodeFetch) {
	if len(pending) == 0 {
		return
	}
	// Every queued episode gets a sidecar, so the ones the apply below does not write come from the database
	written := map[uuid.UUID]bool{}
	defer func() {
		for _, ep := range pending {
			if !written[ep.episodeID] {
				r.deps.WriteEpisodeNFOFromDB(ep.episodeID)
			}
		}
	}()
	// Locked series are asked too. Filling gaps keeps every value an episode holds, and a new episode holds none
	settings, localOnly := fetchSettings(library, r.deps.MetadataSettingsForLibrary(library), false)
	if localOnly || !hasRemoteProvider(settings) {
		return
	}
	seriesID, ok := r.resolveSeriesTMDBID(ctx, seriesMediaID, settings)
	if !ok {
		r.deps.LogDebug("episodes of %s were not fetched: no TMDB id for the series", seriesMediaID)
		return
	}
	fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	for _, ep := range pending {
		if ctx.Err() != nil {
			return
		}
		details, err := fetcher.FetchEpisodeMetadata(seriesID, ep.seasonNumber, ep.episodeNumber)
		if err != nil {
			r.deps.LogDebug("episode S%02dE%02d of %s was not fetched: %v", ep.seasonNumber, ep.episodeNumber, seriesMediaID, err)
			continue
		}
		if err := apply.ApplyEpisodeDetails(ep.episodeID, ep.episodePath, details, metadata.FillEpisodeGaps); err != nil {
			r.deps.LogDebug("episode S%02dE%02d of %s was not written: %v", ep.seasonNumber, ep.episodeNumber, seriesMediaID, err)
			continue
		}
		written[ep.episodeID] = true
	}
}

// Resolves and persists the id from the stored TVDB id when missing
func (r *Scanner) resolveSeriesTMDBID(ctx context.Context, seriesMediaID uuid.UUID, settings models.MetadataSettings) (string, bool) {
	var tmdbID, tvdbID sql.NullInt64
	var imdbID sql.NullString
	if err := r.deps.DB.QueryRow(`SELECT tmdb_id, tvdb_id, imdb_id FROM media WHERE id = $1`, seriesMediaID).Scan(&tmdbID, &tvdbID, &imdbID); err != nil {
		return "", false
	}
	if tmdbID.Valid {
		return strconv.FormatInt(tmdbID.Int64, 10), true
	}
	resolved, ok := metadata.ResolveTMDBID(ctx, settings, metadata.StoredIDs{
		TVDBID: tvdbID.Int64,
		IMDBID: imdbID.String,
	}, true)
	if !ok {
		r.deps.LogDebug("no TMDB id could be resolved for series %s", seriesMediaID)
		return "", false
	}
	// The resolved id points the series at a different catalogue entry, so its stored cast goes back to pending
	_, _ = r.deps.DB.Exec(`
		UPDATE media SET tmdb_id = $2, cast_synced_at = NULL, cast_sync_error = NULL, updated_at = NOW()
		WHERE id = $1
	`, seriesMediaID, resolved)
	return resolved, true
}

// The post-scan retry and the admin's per-item retry both come through here, so they cannot drift apart
func (r *Scanner) RetryMediaMetadata(ctx context.Context, library *models.Library, mediaID uuid.UUID, mediaType, mediaPath, title string) error {
	switch {
	case mediatype.IsSeries(mediaType):
		return r.FetchAndApplyTVMetadata(ctx, library, mediaID, mediaPath, title, true, false)
	case mediatype.IsAlbum(mediaType):
		return r.FetchAndApplyAlbumMetadata(ctx, library, mediaID, mediaPath, false, false)
	default:
		return r.FetchAndApplyMovieMetadata(ctx, library, mediaID, mediaPath, title, true, false)
	}
}

// The 'metadata_review_retry' job, rerunning the automatic fetch for every non-matched item of one library
func (r *Scanner) runMetadataReviewRetryJob(ctx context.Context, job *models.LibraryJob, logf jobLogger, report progressReporter) error {
	library, err := r.deps.LoadLibrary(job.LibraryID)
	if err != nil {
		return err
	}
	return r.retryUnmatchedLibraryMetadata(ctx, library, logf, report, time.Time{})
}

// True for a row no search ever recognised, since it carries no catalogue id at all
func noProviderIDSQL(alias string) string {
	columns := []string{"tmdb_id", "tvdb_id", "imdb_id", "musicbrainz_id", "audiodb_id", "discogs_id", "audible_asin", "storytel_id"}
	parts := make([]string, 0, len(columns))
	for _, column := range columns {
		parts = append(parts, alias+"."+column+" IS NULL")
	}
	return strings.Join(parts, " AND ")
}

// Covers every unmatched, partial or pending item of the library
func (r *Scanner) retryUnmatchedLibraryMetadata(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter, attemptedBefore time.Time) error {
	type retryItem struct {
		mediaID   uuid.UUID
		title     string
		mediaType string
		path      string
	}

	query := `
		SELECT m.id, m.title, m.media_type,
		       COALESCE(ts.root_path, (
		           SELECT mf.file_path FROM media_files mf
		           WHERE mf.media_id = m.id ORDER BY ` + mediatype.PartOrderBy("mf") + ` LIMIT 1
		       ), '')
		FROM media m
		LEFT JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1
		  AND m.metadata_status IN ('unmatched', 'partial', 'pending')
		  AND m.metadata_locked = FALSE
		  AND m.media_type IN ` + mediatype.AllSQL
	args := []any{library.ID}
	if !attemptedBefore.IsZero() {
		// Without a provider id the backoff is skipped, but a row with no file or series folder would come back every scan
		query += ` AND (m.metadata_attempted_at IS NULL OR m.metadata_attempted_at < $2
		           OR (` + noProviderIDSQL("m") + `
		               AND (ts.root_path IS NOT NULL
		                    OR EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = m.id))))`
		args = append(args, attemptedBefore)
	}
	// Items a busy provider kept from an attempt come first, or the same ones miss out on every pass
	query += ` ORDER BY m.metadata_attempted_at NULLS FIRST, m.created_at`
	rows, err := r.deps.DB.Query(query, args...)
	if err != nil {
		return fmt.Errorf("failed to query media for retry: %w", err)
	}
	defer rows.Close()

	var items []retryItem
	scope := scanScopeOf(ctx)
	for rows.Next() {
		var item retryItem
		if err := rows.Scan(&item.mediaID, &item.title, &item.mediaType, &item.path); err != nil {
			r.deps.LogDebug("metadata retry: skipped a row that failed to scan: %v", err)
			continue
		}
		// Rows without a provider id skip the backoff, so a partial scan asks only for the folders it looked at
		if !scope.coversRel(item.path) {
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to query media for retry: %w", err)
	}

	total := len(items)
	var processed, busy int64
	logf.Infof("Retrying metadata for %d items", total)

	pool := newMetaFetchPool(ctx, logf)
	defer pool.wait()
	pauses := &providerWait{left: providerWaitBudget}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := item
		pool.submit(func() {
			done := atomic.AddInt64(&processed, 1)
			if report != nil && total > 0 {
				report(int((done-1)*100/int64(total)), item.title)
			}
			fullPath := mediapath.Resolve(r.deps.Config.MediaPath, item.path)
			if fullPath == "" {
				// NULL metadata_attempted_at would make the backoff clause re-select the row on every scan
				r.MarkMetadataAttempt(item.mediaID, errNoMediaPath)
				logf.Debugf("Skipping %s: no file path", item.title)
				return
			}
			fetchErr := pauses.ask(ctx, logf, func() error {
				return r.RetryMediaMetadata(ctx, library, item.mediaID, item.mediaType, fullPath, item.title)
			})
			if fetchErr != nil && logFetchMiss(logf, item.title, fetchErr) {
				atomic.AddInt64(&busy, 1)
			}
		})
	}
	pool.wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	logBusyProviders(logf, atomic.LoadInt64(&busy))
	// Skipped and partial fetches can return nil, so count the actual grades in bounded batches
	matched := 0
	for batch := range slices.Chunk(items, 500) {
		ids := make([]any, len(batch))
		for i, item := range batch {
			ids[i] = item.mediaID
		}
		var n int
		if err := r.deps.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE metadata_status = 'matched' AND id IN `+database.In(1, len(ids)), ids...).Scan(&n); err != nil {
			return fmt.Errorf("count retried matches: %w", err)
		}
		matched += n
	}
	logf.Infof("Metadata retry complete: %d of %d items matched", matched, total)
	return nil
}
