// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Series libraries a plugin fills, whose files are pointers to videos on another server

package scanner

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const (
	// Whatever is still missing when the budget is spent comes with the next sync, so a slow server never holds up a step
	pluginArtworkBudget  = 15 * time.Second
	pluginArtworkWorkers = 6
	pluginSeriesArtAge   = 7 * 24 * time.Hour
	pluginSubtitleMax    = 8 << 20
	seriesArtworkKey     = "tvshow.nfo"
)

var pluginLanguagePattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,20}$`)

func (r *Scanner) OpenPluginLibrary(ctx context.Context, pluginID string, spec plugins.LibrarySpec) (uuid.UUID, bool, error) {
	var id uuid.UUID
	var name string
	var square, newestFirst bool
	err := r.deps.DB.QueryRowContext(ctx, `SELECT id, name, square_posters, newest_first FROM libraries WHERE plugin_id = $1 AND plugin_key = $2`, pluginID, spec.Key).Scan(&id, &name, &square, &newestFirst)
	if err == nil {
		if name != spec.Name || square != spec.Square || newestFirst != spec.NewestFirst {
			_, err = r.deps.DB.ExecContext(ctx, `UPDATE libraries SET name = $2, square_posters = $3, newest_first = $4, updated_at = NOW() WHERE id = $1`, id, spec.Name, spec.Square, spec.NewestFirst)
		}
		return id, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, err
	}
	id = uuid.New()
	// Seek previews read every video in full, so an admin has to ask for them
	_, err = r.deps.DB.ExecContext(ctx, `
		INSERT INTO libraries (id, name, library_type, advanced_settings, metadata_settings, plugin_id, plugin_key, square_posters, newest_first, sort_order)
		VALUES ($1, $2, 'tv', '{"trickplay_enabled":false}', '{"lookups_enabled":false}', $3, $4, $5, $6, (SELECT COALESCE(MAX(sort_order), 0) + 1 FROM libraries))
	`, id, spec.Name, pluginID, spec.Key, spec.Square, spec.NewestFirst)
	return id, err == nil, err
}

func (r *Scanner) RequestPluginSync(ctx context.Context, library uuid.UUID, asked bool) (bool, error) {
	source := "user"
	if !asked {
		source = "auto"
		var advanced []byte
		if err := r.deps.DB.QueryRowContext(ctx, `SELECT advanced_settings FROM libraries WHERE id = $1`, library).Scan(&advanced); err != nil {
			return false, err
		}
		if !libraryDetectsChanges(advanced) || !r.deps.CurrentScannerSettings().ChangeDetectionEnabled() {
			return false, nil
		}
	}
	_, added, err := r.EnqueueScan(ctx, library, ScanRequest{Source: source})
	return added, err
}

func (r *Scanner) syncPluginLibrary(ctx context.Context, library *models.Library, tally *scanTally, logf jobLogger, report progressReporter) error {
	changes, err := r.deps.SyncPluginLibrary(ctx, library.PluginID, library.PluginKey, report, func(line string) { logf.Infof("%s", line) })
	tally.added, tally.replaced, tally.removed = changes.Added, changes.Replaced, changes.Removed
	logf.Infof("%d videos added, %d replaced, %d removed", changes.Added, changes.Replaced, changes.Removed)
	return err
}

type pluginEpisode struct {
	plugins.LibraryEpisode
	path  string
	still *string
}

// The row a video already has. Number is its place in the season
type pluginEpisodeRow struct {
	fileID, episodeID, seasonID uuid.UUID
	season, number              int
	date                        string
	title, overview, still      string
	minutes                     int
	size, version               int64
}

func seriesFolder(library uuid.UUID, series string) string {
	return filepath.Join(remotemedia.Root(), library.String(), series)
}

// Everything that waits for the other server happens before the transaction opens
func (r *Scanner) StorePluginEpisodes(ctx context.Context, libraryID uuid.UUID, source string, batch plugins.LibraryBatch) (plugins.LibraryChanges, error) {
	var changes plugins.LibraryChanges
	if len(batch.Episodes) == 0 {
		return changes, nil
	}
	library, err := r.deps.LoadLibrary(libraryID)
	if err != nil {
		return changes, err
	}
	folder := seriesFolder(libraryID, batch.Series.ID)
	episodes := make([]*pluginEpisode, 0, len(batch.Episodes))
	for _, episode := range batch.Episodes {
		extension := strings.ToLower(filepath.Ext(cmp.Or(episode.File, episode.URL)))
		if extension == "" || len(extension) > 6 {
			extension = ".mp4"
		}
		episodes = append(episodes, &pluginEpisode{LibraryEpisode: episode, path: filepath.Join(folder, episode.ID+extension)})
	}
	// Numbers are handed out in this order, so a first sync needs no renumbering
	slices.SortFunc(episodes, func(a, b *pluginEpisode) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(a.ID, b.ID))
	})
	poster, backdrop, err := r.storePluginFiles(ctx, source, folder, batch.Series, episodes, library.SquarePosters)
	if err != nil {
		return changes, err
	}

	names, err := folderNames(folder)
	if err != nil {
		return changes, err
	}
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return changes, err
	}
	defer func() { _ = tx.Rollback() }()
	mediaID, seriesID, created, locked, err := r.ensurePluginSeries(ctx, tx, library, batch.Series, folder, poster, backdrop, episodes)
	if err != nil {
		return changes, err
	}
	known, err := pluginEpisodeRows(ctx, tx, mediaID)
	if err != nil {
		return changes, err
	}
	writer := pluginEpisodeWriter{scanner: r, ctx: ctx, tx: tx, mediaID: mediaID, seriesID: seriesID, locked: locked, known: known, names: names, seasons: map[int]uuid.UUID{}, last: map[int]int{}}
	for _, row := range known {
		writer.seasons[row.season] = row.seasonID
		writer.last[row.season] = max(writer.last[row.season], row.number)
	}
	for _, episode := range episodes {
		if err := writer.store(episode, &changes); err != nil {
			return plugins.LibraryChanges{}, fmt.Errorf("store %s: %w", episode.ID, err)
		}
	}
	if err := writer.renumber(); err != nil {
		return plugins.LibraryChanges{}, err
	}
	// Also drops a season its last video moved out of
	if _, err := pruneEmptySeries(tx, mediaID); err != nil {
		return plugins.LibraryChanges{}, err
	}
	if err := tx.Commit(); err != nil {
		return plugins.LibraryChanges{}, err
	}
	if source, ok := remotemedia.SourceNamed(source); ok && source.Folder != "" {
		for _, episode := range episodes {
			if !remotemedia.Streamed(episode.path) {
				changes.Local++
			}
		}
	}
	if created {
		r.emitMediaAdded(library, mediaID, batch.Series.Title, "tv_series")
	}
	return changes, nil
}

func folderNames(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for n, entry := range entries {
		names[n] = entry.Name()
	}
	return names, nil
}

// Writes the pointers and fetches the pictures and subtitles beside them. Pictures that fail are left for the next sync
func (r *Scanner) storePluginFiles(ctx context.Context, sourceName, folder string, series plugins.LibrarySeries, episodes []*pluginEpisode, square bool) (poster, backdrop *string, err error) {
	source, ok := remotemedia.SourceNamed(sourceName)
	if !ok {
		return nil, nil, remotemedia.ErrNoSource
	}
	cache := r.deps.Config.MetadataCachePath
	var tasks []func(ctx context.Context) error
	picture := func(key, kind, ref string, stale func(path string) bool, fit bool) {
		if ref == "" {
			return
		}
		if stored := metadata.FindImagePath(key, kind, "cache", cache); stored != "" && !stale(stored) {
			return
		}
		tasks = append(tasks, func(ctx context.Context) error {
			body, err := source.Get(ctx, ref)
			if err != nil {
				return err
			}
			defer body.Close()
			written, err := metadata.SaveImage(body, ref, metadata.GetImagePath(key, kind, "cache", cache), metadata.MaxImageBytes)
			if err == nil && fit {
				_, err = metadata.FitPoster(written)
			}
			return err
		})
	}
	seriesKey := filepath.Join(folder, seriesArtworkKey)
	aged := func(path string) bool {
		info, err := os.Stat(path)
		return err != nil || time.Since(info.ModTime()) > pluginSeriesArtAge
	}
	picture(seriesKey, "poster", series.Poster, aged, !square)
	picture(seriesKey, "backdrop", series.Backdrop, aged, false)

	for _, episode := range episodes {
		replaced, err := remotemedia.Write(episode.path, remotemedia.Pointer{Source: sourceName, URL: episode.URL, File: episode.File, Size: episode.Size}, time.Unix(episode.Version, 0))
		if err != nil {
			return nil, nil, err
		}
		picture(episode.path, "still", episode.Image, func(string) bool { return replaced }, false)
		tasks = append(tasks, subtitleTasks(source, episode, replaced)...)
	}
	r.runPluginTasks(ctx, tasks)

	stored := func(key, kind string) *string {
		if path := metadata.FindImagePath(key, kind, "cache", cache); path != "" {
			return r.deps.AssetURLFromPath(folder, path)
		}
		return nil
	}
	for _, episode := range episodes {
		episode.still = stored(episode.path, "still")
	}
	return stored(seriesKey, "poster"), stored(seriesKey, "backdrop"), ctx.Err()
}

func subtitleTasks(source remotemedia.Source, episode *pluginEpisode, replaced bool) []func(ctx context.Context) error {
	stem := strings.TrimSuffix(episode.path, filepath.Ext(episode.path))
	wanted := map[string]string{}
	for _, subtitle := range episode.Subtitles {
		extension := strings.ToLower(filepath.Ext(subtitle.URL))
		if extension != ".vtt" && extension != ".srt" || !pluginLanguagePattern.MatchString(subtitle.Language) {
			continue
		}
		name := stem + "." + strings.ToLower(subtitle.Language)
		if subtitle.Forced {
			name += ".forced"
		}
		wanted[name+extension] = subtitle.URL
	}
	for _, extension := range []string{".vtt", ".srt"} {
		stored, _ := filepath.Glob(stem + ".*" + extension)
		for _, path := range stored {
			if _, ok := wanted[path]; !ok {
				_ = os.Remove(path)
			}
		}
	}
	var tasks []func(ctx context.Context) error
	for path, ref := range wanted {
		if _, err := os.Stat(path); err == nil && !replaced {
			continue
		}
		tasks = append(tasks, func(ctx context.Context) error {
			body, err := source.Get(ctx, ref)
			if err != nil {
				return err
			}
			defer body.Close()
			text, err := io.ReadAll(io.LimitReader(body, pluginSubtitleMax))
			if err != nil {
				return err
			}
			return atomicfile.WriteFile(path, text, 0o644)
		})
	}
	return tasks
}

func (r *Scanner) runPluginTasks(ctx context.Context, tasks []func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(ctx, pluginArtworkBudget)
	defer cancel()
	slots := make(chan struct{}, pluginArtworkWorkers)
	var running sync.WaitGroup
	for _, task := range tasks {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		running.Go(func() {
			defer func() { <-slots }()
			if err := task(ctx); err != nil {
				r.deps.LogDebug("plugin library: a picture or subtitle was not fetched: %v", err)
			}
		})
	}
	running.Wait()
}

func clipped(text string, runes int) string {
	text = strings.TrimSpace(text)
	if short := []rune(text); len(short) > runes {
		return string(short[:runes])
	}
	return text
}

// Titles a plugin fills count as matched, since no provider knows them. A lock keeps the texts an admin wrote, and chosen artwork stays
func (r *Scanner) ensurePluginSeries(ctx context.Context, tx *sql.Tx, library *models.Library, series plugins.LibrarySeries, folder string, poster, backdrop *string, episodes []*pluginEpisode) (mediaID, seriesID uuid.UUID, created, locked bool, err error) {
	root := r.deps.RelativeFromMediaRoot(folder)
	title, overview := clipped(series.Title, 500), database.NullIfBlank(series.Overview)
	err = tx.QueryRowContext(ctx, `
		SELECT m.id, ts.id, m.metadata_locked FROM media m JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1 AND ts.root_path = $2
	`, library.ID, root).Scan(&mediaID, &seriesID, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		mediaID, seriesID, created = uuid.New(), uuid.New(), true
		added := time.Now()
		for _, episode := range episodes {
			if at := time.Unix(episode.Added, 0); episode.Added > 0 && at.Before(added) {
				added = at
			}
		}
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO media (id, library_id, title, overview, media_type, poster_url, backdrop_url, metadata_status, trailers, cast_synced_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'tv_series', $5, $6, 'matched', '{}', NOW(), $7, NOW())
		`, mediaID, library.ID, title, overview, poster, backdrop, added.UTC()); err != nil {
			return
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO tv_series (id, media_id, root_path) VALUES ($1, $2, $3)`, seriesID, mediaID, root)
		return
	}
	if err != nil {
		return
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE media SET
		    title = CASE WHEN metadata_locked THEN title ELSE $2 END,
		    overview = CASE WHEN metadata_locked THEN overview ELSE $3 END,
		    poster_url = CASE WHEN poster_chosen THEN poster_url ELSE COALESCE($4, poster_url) END,
		    backdrop_url = CASE WHEN backdrop_chosen THEN backdrop_url ELSE COALESCE($5, backdrop_url) END,
		    updated_at = NOW()
		WHERE id = $1 AND ((NOT metadata_locked AND (title IS DISTINCT FROM $2 OR overview IS DISTINCT FROM $3))
		   OR (NOT poster_chosen AND poster_url IS DISTINCT FROM COALESCE($4, poster_url))
		   OR (NOT backdrop_chosen AND backdrop_url IS DISTINCT FROM COALESCE($5, backdrop_url)))
	`, mediaID, title, overview, poster, backdrop)
	return
}

// Keyed by the name of the pointer without its extension, which is the id the plugin knows the video by
func pluginEpisodeRows(ctx context.Context, tx *sql.Tx, mediaID uuid.UUID) (map[string]*pluginEpisodeRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, COALESCE(mf.file_size, 0), COALESCE(mf.mtime, 0), te.id, te.season_id, s.season_number, te.episode_number,
		       te.air_date, COALESCE(te.title, ''), COALESCE(te.overview, ''), COALESCE(te.still_url, ''), COALESCE(te.duration_minutes, 0)
		FROM media_files mf
		JOIN tv_episodes te ON te.media_file_id = mf.id
		JOIN tv_seasons s ON s.id = te.season_id
		WHERE mf.media_id = $1
	`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[string]*pluginEpisodeRow{}
	for rows.Next() {
		var row pluginEpisodeRow
		var path string
		var date sql.NullTime
		if err := rows.Scan(&row.fileID, &path, &row.size, &row.version, &row.episodeID, &row.seasonID, &row.season, &row.number,
			&date, &row.title, &row.overview, &row.still, &row.minutes); err != nil {
			return nil, err
		}
		if date.Valid {
			row.date = date.Time.Format(time.DateOnly)
		}
		known[pointerID(path)] = &row
	}
	return known, rows.Err()
}

func pointerID(path string) string {
	name := filepath.Base(filepath.FromSlash(path))
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// Known, seasons and last follow every write, so the seasons can be put in order at the end
type pluginEpisodeWriter struct {
	scanner           *Scanner
	ctx               context.Context
	tx                *sql.Tx
	mediaID, seriesID uuid.UUID
	locked            bool
	known             map[string]*pluginEpisodeRow
	names             []string
	seasons           map[int]uuid.UUID
	last              map[int]int
}

func (w *pluginEpisodeWriter) store(episode *pluginEpisode, changes *plugins.LibraryChanges) error {
	title, overview := clipped(episode.Title, 500), strings.TrimSpace(episode.Overview)
	minutes := int(math.Ceil(episode.Duration / 60))
	row, exists := w.known[episode.ID]
	if !exists {
		return w.insert(episode, title, overview, minutes, changes)
	}
	if row.size != episode.Size || row.version != episode.Version {
		if err := w.replaceFile(episode, row); err != nil {
			return err
		}
		changes.Replaced++
	}
	still := row.still
	if episode.still != nil {
		still = *episode.still
	}
	if w.locked {
		title, overview, still = row.title, row.overview, row.still
	}
	if row.season != episode.Season {
		season, err := w.season(episode.Season)
		if err != nil {
			return err
		}
		row.season, row.seasonID, row.number = episode.Season, season, w.next(episode.Season)
	} else if row.date == episode.Date && row.title == title && row.overview == overview && row.still == still && row.minutes == minutes {
		return w.storeSubtitles(episode, row.fileID)
	}
	row.date = episode.Date
	if _, err := w.tx.ExecContext(w.ctx, `
		UPDATE tv_episodes SET season_id = $2, episode_number = $3, title = $4, overview = $5, still_url = $6, air_date = $7, duration_minutes = $8, updated_at = NOW()
		WHERE id = $1
	`, row.episodeID, row.seasonID, row.number, title, database.NullIfBlank(overview), database.NullIfBlank(still), database.NullIfBlank(episode.Date), minutes); err != nil {
		return err
	}
	return w.storeSubtitles(episode, row.fileID)
}

func (w *pluginEpisodeWriter) insert(episode *pluginEpisode, title, overview string, minutes int, changes *plugins.LibraryChanges) error {
	season, err := w.season(episode.Season)
	if err != nil {
		return err
	}
	added := time.Now()
	if episode.Added > 0 {
		added = time.Unix(episode.Added, 0)
	}
	row := &pluginEpisodeRow{fileID: uuid.New(), episodeID: uuid.New(), seasonID: season, season: episode.Season, number: w.next(episode.Season), date: episode.Date}
	path := w.scanner.deps.RelativeFromMediaRoot(episode.path)
	if _, err := w.tx.ExecContext(w.ctx, `
		INSERT INTO media_files (id, media_id, file_path, mime_type, container, segments_analysed_at, created_at) VALUES ($1, $2, $3, $4, $5, NOW(), $6)
	`, row.fileID, w.mediaID, path, database.NullIfBlank(mime.TypeByExtension(filepath.Ext(path))), containerOf(path), added.UTC()); err != nil {
		return err
	}
	if err := w.replaceFile(episode, row); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `
		INSERT INTO tv_episodes (id, season_id, episode_number, title, overview, still_url, air_date, duration_minutes, file_path, media_file_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, row.episodeID, season, row.number, title, database.NullIfBlank(overview), episode.still, database.NullIfBlank(episode.Date), minutes, path, row.fileID, added.UTC()); err != nil {
		return err
	}
	w.known[episode.ID] = row
	changes.Added++
	return w.storeSubtitles(episode, row.fileID)
}

// What a probe of the file would find, which the other server already knows
func (w *pluginEpisodeWriter) replaceFile(episode *pluginEpisode, row *pluginEpisodeRow) error {
	var audio []audioTrackRow
	codec := ""
	for n, track := range episode.Audio {
		if n == 0 {
			codec = track.Codec
		}
		audio = append(audio, audioTrackRow{language: clipped(track.Language, 10), codec: track.Codec, def: n == 0, index: track.Index})
	}
	if _, err := w.tx.ExecContext(w.ctx, `
		UPDATE media_files SET file_size = $2, mtime = $3, duration_seconds = $4, video_codec = $5, audio_codec = $6, width = $7, height = $8, missing_since = NULL
		WHERE id = $1
	`, row.fileID, episode.Size, episode.Version, int(math.Round(episode.Duration)), database.NullIfBlank(episode.VideoCodec), database.NullIfBlank(codec),
		sql.NullInt32{Int32: int32(episode.Width), Valid: episode.Width > 0}, sql.NullInt32{Int32: int32(episode.Height), Valid: episode.Height > 0}); err != nil {
		return err
	}
	return storeMediaTracks(w.tx, row.fileID, audio, nil)
}

func containerOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv", ".webm":
		return "matroska,webm"
	}
	return "mov,mp4,m4a,3gp,3g2,mj2"
}

func (w *pluginEpisodeWriter) storeSubtitles(episode *pluginEpisode, fileID uuid.UUID) error {
	found := sidecarRowsFrom(transcode.SidecarSubtitlesAmong(episode.path, w.names), 0)
	rows, err := w.tx.QueryContext(w.ctx, `SELECT source_path FROM media_subtitle_tracks WHERE media_file_id = $1 AND source_path IS NOT NULL ORDER BY track_index`, fileID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var stored []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return err
		}
		stored = append(stored, path)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if slices.EqualFunc(stored, found, func(path string, track subtitleTrackRow) bool { return path == track.sourcePath }) {
		return nil
	}
	if _, err := w.tx.ExecContext(w.ctx, `DELETE FROM media_subtitle_tracks WHERE media_file_id = $1`, fileID); err != nil {
		return err
	}
	for n, track := range found {
		if err := insertSubtitleTrack(w.tx, fileID, track, n); err != nil {
			return err
		}
	}
	return nil
}

func (w *pluginEpisodeWriter) next(season int) int {
	w.last[season]++
	return w.last[season]
}

func (w *pluginEpisodeWriter) season(number int) (uuid.UUID, error) {
	if id, ok := w.seasons[number]; ok {
		return id, nil
	}
	var id uuid.UUID
	err := w.tx.QueryRowContext(w.ctx, `SELECT id FROM tv_seasons WHERE series_id = $1 AND season_number = $2`, w.seriesID, number).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		id = uuid.New()
		_, err = w.tx.ExecContext(w.ctx, `INSERT INTO tv_seasons (id, series_id, season_number, created_at) VALUES ($1, $2, $3, NOW())`, id, w.seriesID, number)
	}
	if err != nil {
		return uuid.Nil, err
	}
	w.seasons[number] = id
	return id, nil
}

// Seasons whose numbers follow the dates stay untouched, gaps of deleted videos included. The others are counted anew from one
func (w *pluginEpisodeWriter) renumber() error {
	bySeason := map[int][]string{}
	for id, row := range w.known {
		bySeason[row.season] = append(bySeason[row.season], id)
	}
	for number, ids := range bySeason {
		slices.SortFunc(ids, func(a, b string) int {
			return cmp.Or(cmp.Compare(w.known[a].date, w.known[b].date), cmp.Compare(a, b))
		})
		if slices.IsSortedFunc(ids, func(a, b string) int { return cmp.Compare(w.known[a].number, w.known[b].number) }) {
			continue
		}
		// Every number is unique within its season at any moment, so the old ones step aside first
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE tv_episodes SET episode_number = -1 - episode_number WHERE season_id = $1`, w.seasons[number]); err != nil {
			return err
		}
		for n, id := range ids {
			if _, err := w.tx.ExecContext(w.ctx, `UPDATE tv_episodes SET episode_number = $2, updated_at = NOW() WHERE id = $1`, w.known[id].episodeID, n+1); err != nil {
				return err
			}
			w.known[id].number = n + 1
		}
	}
	return nil
}

// Removes every video of the library the list does not hold, and a series with its last one
func (r *Scanner) PrunePluginEpisodes(ctx context.Context, library uuid.UUID, keep []string) (plugins.LibraryChanges, error) {
	var changes plugins.LibraryChanges
	kept := make(map[string]struct{}, len(keep))
	for _, id := range keep {
		kept[id] = struct{}{}
	}
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.media_id, mf.file_path FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE m.library_id = $1
	`, library)
	if err != nil {
		return changes, err
	}
	defer rows.Close()
	type goneFile struct {
		id, media uuid.UUID
		path      string
	}
	var gone []goneFile
	for rows.Next() {
		var file goneFile
		if err := rows.Scan(&file.id, &file.media, &file.path); err != nil {
			return changes, err
		}
		if _, ok := kept[pointerID(file.path)]; !ok {
			gone = append(gone, file)
		}
	}
	if err := rows.Err(); err != nil || len(gone) == 0 {
		return changes, err
	}
	rows.Close()

	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return changes, err
	}
	defer func() { _ = tx.Rollback() }()
	series := map[uuid.UUID]string{}
	for _, file := range gone {
		for _, query := range []string{`DELETE FROM tv_episodes WHERE media_file_id = $1`, `DELETE FROM media_files WHERE id = $1`} {
			if _, err := tx.ExecContext(ctx, query, file.id); err != nil {
				return changes, err
			}
		}
		series[file.media] = filepath.Dir(mediapath.Resolve(r.deps.Config.MediaPath, file.path))
	}
	var empty []string
	for media, folder := range series {
		removed, err := pruneEmptySeries(tx, media)
		if err != nil {
			return changes, err
		}
		if removed > 0 {
			empty = append(empty, folder)
		}
	}
	if err := tx.Commit(); err != nil {
		return changes, err
	}
	for _, file := range gone {
		r.removePluginFiles(mediapath.Resolve(r.deps.Config.MediaPath, file.path))
	}
	for _, folder := range empty {
		r.removePluginFiles(filepath.Join(folder, seriesArtworkKey))
		if remotemedia.Holds(folder) {
			_ = os.RemoveAll(folder)
		}
	}
	changes.Removed = len(gone)
	return changes, nil
}

// The pointer with the subtitles and pictures that were stored for it
func (r *Scanner) removePluginFiles(path string) {
	if !remotemedia.Holds(path) {
		return
	}
	for _, kind := range []string{"still", "poster", "backdrop"} {
		if image := metadata.FindImagePath(path, kind, "cache", r.deps.Config.MetadataCachePath); image != "" {
			_ = os.Remove(image)
		}
	}
	sidecars, _ := filepath.Glob(strings.TrimSuffix(path, filepath.Ext(path)) + ".*")
	for _, sidecar := range sidecars {
		_ = os.Remove(sidecar)
	}
}

func (r *Scanner) PluginEpisodeFiles(ctx context.Context, library uuid.UUID) (map[string]string, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT CAST(mf.id AS TEXT), mf.file_path FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE m.library_id = $1
	`, library)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]string{}
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		files[pointerID(path)] = id
	}
	return files, rows.Err()
}
