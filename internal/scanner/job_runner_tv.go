// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TV library scanning, covering show, season and episode discovery, episode NFOs and provider metadata for series

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

var seasonDirPattern = regexp.MustCompile(`(?i)(` + mediatype.SeasonWordPattern + `)\s*([0-9]+)`)
var shortSeasonPattern = regexp.MustCompile(`(?i)^s\d{1,4}$`)
var multiEpisodeTailPattern = regexp.MustCompile(`(?i)^(?:[\s._-]*e|-)(\d{1,4})`)
var errNoEpisodeNumber = errors.New("no episode number in filename")
var episodeWordPattern = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:episode|épisode|episodio|folge)[\s._-]*(\d{1,4})(?:[^\d]|$)`)
var leadingEpisodePattern = regexp.MustCompile(`^(\d{1,4})(?:[\s._-]|$)`)
var episodeOnlyPattern = regexp.MustCompile(`(?i)(?:\bep?\.?\s*|[\-_]\s*)(\d{1,4})(?:\b|[\s._\-])`)

func (r *Scanner) scanTVLibrary(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	var showPaths []string
	seen := map[string]struct{}{}
	scope := scanScopeOf(ctx)
	for _, libraryPath := range library.Paths {
		root := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			logf.Warnf("Skipping TV root %s: %v", root, err)
			continue
		}
		for _, dir := range scope.dirs(root) {
			// Top-level folders sit one level below their root, which keeps the grouping depth a full scan allows
			depth := 0
			if dir != root {
				depth = 1
			}
			for _, showPath := range r.collectTVShowPaths(ctx, dir, depth, logf) {
				cleaned := filepath.Clean(showPath)
				if _, exists := seen[cleaned]; exists {
					continue
				}
				seen[cleaned] = struct{}{}
				showPaths = append(showPaths, cleaned)
			}
		}
	}

	endDiscovery(ctx)
	known := r.loadKnownFiles(library.ID)
	pool := newMetaFetchPool(ctx, logf)
	defer pool.wait()

	totalShows := 0
	totalEpisodes := 0
	failed := 0
	total := len(showPaths)
	logf.Infof("Found %d TV shows to index", total)
	if report != nil {
		report(0, fmt.Sprintf("Found %d shows", total))
	}
	for i, showPath := range showPaths {
		if err := ctx.Err(); err != nil {
			return err
		}
		showName := filepath.Base(showPath)
		logf.Debugf("Indexing show %d/%d: %s", i+1, total, showName)
		if report != nil {
			progress := 0
			if total > 0 {
				progress = (i * 100) / total
			}
			report(progress, showName)
		}
		added, episodes, err := r.processTVShow(ctx, library, showPath, "tv_series", logf, known, pool)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			logf.Warnf("Failed to index show %s: %v", showPath, err)
			failed++
			continue
		}
		if added {
			totalShows++
		}
		totalEpisodes += episodes
	}

	if report != nil {
		report(99, "Fetching metadata...")
	}
	pool.wait()

	if err := r.cleanupMissingFiles(ctx, library, logf); err != nil {
		logf.Warnf("Could not finish missing-file cleanup, the indexed files are kept: %v", err)
	}
	r.reconcileSidecarSubtitles(ctx, library)
	logf.Summaryf(failed, totalShows+totalEpisodes, "TV scan summary: %d shows processed, %d episodes indexed", totalShows, totalEpisodes)
	return nil
}

func (r *Scanner) collectTVShowPaths(ctx context.Context, root string, depth int, logf jobLogger) []string {
	if r.isTVShowDir(ctx, root) {
		return []string{root}
	}
	if depth > 1 {
		return nil
	}

	entries, err := scanReadDir(ctx, root)
	if err != nil {
		logf.Errorf("Failed to read %s: %v", root, err)
		return nil
	}

	var showPaths []string
	for _, entry := range entries {
		if !entryIsDir(root, entry) || mediatype.IsIgnoredDir(entry.Name()) || mediatype.IsExtrasDir(entry.Name()) {
			continue
		}
		child := filepath.Join(root, entry.Name())
		if r.isTVShowDir(ctx, child) {
			showPaths = append(showPaths, child)
			continue
		}
		showPaths = append(showPaths, r.collectTVShowPaths(ctx, child, depth+1, logf)...)
	}
	return showPaths
}

func (r *Scanner) isTVShowDir(ctx context.Context, path string) bool {
	entries, err := scanReadDir(ctx, path)
	if err != nil {
		return false
	}

	hasVideoFile := false
	hasChildDir := false
	for _, entry := range entries {
		name := entry.Name()
		isDirEntry := entryIsDir(path, entry)
		if mediatype.IsIgnoredDir(name) || (isDirEntry && mediatype.IsExtrasDir(name)) {
			continue
		}
		if !isDirEntry && strings.EqualFold(name, "tvshow.nfo") {
			return true
		}
		if isDirEntry && looksLikeSeasonDir(name) {
			return true
		}
		if isDirEntry {
			hasChildDir = true
		} else if mediatype.ShouldIndex("tv", filepath.Join(path, name)) {
			hasVideoFile = true
		}
	}
	return hasVideoFile && !hasChildDir
}

func looksLikeSeasonDir(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return seasonDirPattern.MatchString(name) ||
		strings.HasPrefix(lower, "saison") ||
		strings.HasPrefix(lower, "season") ||
		strings.HasPrefix(lower, "staffel") ||
		strings.HasPrefix(lower, "stagione") ||
		strings.HasPrefix(lower, "temporada") ||
		shortSeasonPattern.MatchString(name) ||
		isSpecialsDirName(name)
}

func isSpecialsDirName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "specials" || lower == "special"
}

func (r *Scanner) processTVShow(ctx context.Context, library *models.Library, showPath, mediaType string, logf jobLogger, known map[string]knownMediaFile, pool *metaFetchPool) (bool, int, error) {
	showTitle := filepath.Base(showPath)
	if nfoPath := metadata.FindTVShowNFO(showPath); nfoPath != "" {
		if details, err := metadata.ParseTVShowNFO(nfoPath); err == nil && strings.TrimSpace(details.Title) != "" {
			showTitle = details.Title
		}
	}
	rootRel := r.deps.RelativeFromMediaRoot(showPath)

	var mediaID, seriesID uuid.UUID
	err := r.deps.DB.QueryRow(`
		SELECT m.id, ts.id
		FROM media m
		JOIN tv_series ts ON ts.media_id = m.id
		WHERE m.library_id = $1 AND ts.root_path = $2
	`, library.ID, rootRel).Scan(&mediaID, &seriesID)

	created := false
	if err == sql.ErrNoRows {
		mediaID = uuid.New()
		seriesID = uuid.New()
		// An item typed as a series without its series row can be neither rescanned nor undone
		tx, err := r.deps.DB.BeginTx(ctx, nil)
		if err != nil {
			return false, 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO media (id, library_id, title, media_type, created_at, updated_at)
			VALUES ($1, $2, $3, $4, NOW(), NOW())
		`, mediaID, library.ID, showTitle, mediaType); err != nil {
			_ = tx.Rollback()
			return false, 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tv_series (id, media_id, total_seasons, total_episodes, root_path)
			VALUES ($1, $2, 0, 0, $3)
		`, seriesID, mediaID, rootRel); err != nil {
			_ = tx.Rollback()
			return false, 0, err
		}
		if err := tx.Commit(); err != nil {
			return false, 0, err
		}
		created = true
		r.emitMediaAdded(library, mediaID, showTitle, mediaType)
	} else if err != nil {
		return false, 0, err
	}

	seasonEntries, err := scanReadDir(ctx, showPath)
	if err != nil {
		return created, 0, err
	}

	totalEpisodes := 0
	var firstErr error
	unnamed := 0
	firstUnnamed := ""
	var pendingEpisodes []pendingEpisodeFetch
	hasDirectEpisodeFiles := false
	for _, entry := range seasonEntries {
		isDirEntry := entryIsDir(showPath, entry)
		// Inside a show folder every extras name holds extras, Shorts and Other included
		if mediatype.IsIgnoredDir(entry.Name()) || (isDirEntry && skipsTitleDir(entry.Name(), true)) {
			continue
		}
		seasonPath := filepath.Join(showPath, entry.Name())
		if !isDirEntry {
			if mediatype.ShouldIndex("tv", seasonPath) {
				hasDirectEpisodeFiles = true
			}
			continue
		}
		seasonNumber := parseSeasonNumber(entry.Name())
		result, err := r.processTVSeason(ctx, library, showTitle, seriesID, mediaID, seasonNumber, seasonPath, false, logf, known, &pendingEpisodes)
		if err != nil {
			if ctx.Err() != nil {
				return created, totalEpisodes, err
			}
			logf.Warnf("Failed to index season %s: %v", seasonPath, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		totalEpisodes += result.episodes
		unnamed += result.unnamed
		if firstUnnamed == "" {
			firstUnnamed = result.firstUnnamed
		}
	}
	if hasDirectEpisodeFiles {
		result, err := r.processTVSeason(ctx, library, showTitle, seriesID, mediaID, 1, showPath, true, logf, known, &pendingEpisodes)
		if err != nil {
			if ctx.Err() != nil {
				return created, totalEpisodes, err
			}
			logf.Warnf("Failed to index direct episodes in %s: %v", showPath, err)
			if firstErr == nil {
				firstErr = err
			}
		} else {
			totalEpisodes += result.episodes
			unnamed += result.unnamed
			if firstUnnamed == "" {
				firstUnnamed = result.firstUnnamed
			}
		}
	}
	if unnamed > 0 {
		logf.Warnf("Could not read an episode number from %d files in %s, first one %s", unnamed, showTitle, firstUnnamed)
	}

	if err := refreshSeriesTotals(r.deps.DB, seriesID); err != nil {
		logf.Warnf("Failed to update series totals: %v", err)
		if firstErr == nil {
			firstErr = err
		}
	}

	if created || len(pendingEpisodes) > 0 {
		seriesCreated := created
		pending := pendingEpisodes
		pool.submit(func() {
			// Series whose first attempt came back thin are retried here too, since created is false on every later scan
			if seriesCreated || !r.mediaMetadataComplete(mediaID) {
				_ = r.FetchAndApplyTVMetadata(ctx, library, mediaID, showPath, showTitle, false, false)
			}
			r.fetchScannedEpisodeMetadata(ctx, library, mediaID, pending)
		})
	}

	return created, totalEpisodes, firstErr
}

type sqlExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

// The time a sidecar says its title joined a library, which a move to Matinee must not reset. table is media, tv_seasons or tv_episodes
func setDateAdded(db sqlExecer, table string, id uuid.UUID, added *time.Time) error {
	if added == nil {
		return nil
	}
	_, err := db.Exec(`UPDATE `+table+` SET created_at = $2 WHERE id = $1`, id, *added)
	return err
}

const (
	seriesEpisodeCountSQL = `(SELECT COUNT(*) FROM tv_episodes te JOIN tv_seasons s ON te.season_id = s.id WHERE s.series_id = tv_series.id)`
	seriesSeasonCountSQL  = `(SELECT COUNT(*) FROM tv_seasons s WHERE s.series_id = tv_series.id)`
	seasonEpisodeCountSQL = `(SELECT COUNT(*) FROM tv_episodes WHERE season_id = tv_seasons.id)`
)

// Rows whose counts already hold are left alone, so a scan that found nothing new writes nothing here
func refreshSeriesTotals(db sqlExecer, seriesID uuid.UUID) error {
	_, err := db.Exec(`
		UPDATE tv_series
		SET total_episodes = `+seriesEpisodeCountSQL+`, total_seasons = `+seriesSeasonCountSQL+`, updated_at = NOW()
		WHERE tv_series.id = $1
		  AND (total_episodes IS DISTINCT FROM `+seriesEpisodeCountSQL+` OR total_seasons IS DISTINCT FROM `+seriesSeasonCountSQL+`)
	`, seriesID)
	return err
}

// The season at $1, or every season of the series at $1, takes its episode count only when the count changed
func refreshSeasonCounts(db sqlExecer, key string, id uuid.UUID) error {
	_, err := db.Exec(`
		UPDATE tv_seasons
		SET episode_count = `+seasonEpisodeCountSQL+`, updated_at = NOW()
		WHERE `+key+` = $1 AND episode_count IS DISTINCT FROM `+seasonEpisodeCountSQL, id)
	return err
}

// Drops empty seasons and shows and recounts surviving shows in the caller's transaction
func pruneEmptySeries(tx *sql.Tx, mediaID uuid.UUID) (int64, error) {
	if _, err := tx.Exec(`
		DELETE FROM tv_seasons
		WHERE series_id IN (SELECT id FROM tv_series WHERE media_id = $1)
		  AND NOT EXISTS (SELECT 1 FROM tv_episodes te WHERE te.season_id = tv_seasons.id)
	`, mediaID); err != nil {
		return 0, err
	}
	result, err := tx.Exec(`
		DELETE FROM media
		WHERE id = $1
		  AND NOT EXISTS (
		      SELECT 1 FROM tv_seasons s JOIN tv_series ts ON ts.id = s.series_id WHERE ts.media_id = media.id
		  )
		  AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id)
	`, mediaID)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil || removed > 0 {
		return removed, err
	}
	var seriesID uuid.UUID
	if err := tx.QueryRow(`SELECT id FROM tv_series WHERE media_id = $1`, mediaID).Scan(&seriesID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if err := refreshSeasonCounts(tx, "series_id", seriesID); err != nil {
		return 0, err
	}
	return 0, refreshSeriesTotals(tx, seriesID)
}

type seasonScanResult struct {
	episodes     int
	unnamed      int
	firstUnnamed string
}

// Returns the season row, creating it and applying season.nfo on first sight
func (r *Scanner) ensureTVSeason(library *models.Library, seriesID, mediaID uuid.UUID, seasonNumber int, seasonPath string, seasonIsShowRoot bool) (uuid.UUID, error) {
	folderRel := r.deps.RelativeFromMediaRoot(seasonPath)

	var seasonID uuid.UUID
	err := r.deps.DB.QueryRow(`
		SELECT id FROM tv_seasons WHERE series_id = $1 AND season_number = $2
	`, seriesID, seasonNumber).Scan(&seasonID)
	if err == sql.ErrNoRows {
		seasonID = uuid.New()
		if _, err := r.deps.DB.Exec(`
			INSERT INTO tv_seasons (id, series_id, season_number, folder_path, created_at)
			VALUES ($1, $2, $3, $4, NOW())
		`, seasonID, seriesID, seasonNumber, folderRel); err != nil {
			return uuid.Nil, err
		}
	} else if err != nil {
		return uuid.Nil, err
	}

	seasonMeta, err := metadata.ParseSeasonNFO(filepath.Join(seasonPath, "season.nfo"))
	if err == nil && seasonMeta != nil {
		posterURL := r.deps.AssetURLFromPath(seasonPath, seasonMeta.Poster)
		var airDate sql.NullTime
		if seasonMeta.AirDate != nil {
			airDate = sql.NullTime{Time: *seasonMeta.AirDate, Valid: true}
		}
		_, _ = r.deps.DB.Exec(`
			UPDATE tv_seasons
			SET title = COALESCE($2, title),
			    overview = COALESCE($3, overview),
			    poster_url = COALESCE($4, poster_url),
			    air_date = COALESCE($5, air_date),
			    updated_at = NOW()
			WHERE id = $1
			  AND (title IS DISTINCT FROM COALESCE($2, title) OR overview IS DISTINCT FROM COALESCE($3, overview)
			    OR poster_url IS DISTINCT FROM COALESCE($4, poster_url) OR air_date IS DISTINCT FROM COALESCE($5, air_date))
		`, seasonID, database.NullIfBlank(seasonMeta.Title), database.NullIfBlank(seasonMeta.Overview), posterURL, airDate)

		_ = setDateAdded(r.deps.DB, "tv_seasons", seasonID, seasonMeta.DateAdded)

		if posterURL != nil {
			_, _ = r.deps.DB.Exec(`
				UPDATE media SET poster_url = COALESCE(poster_url, $2) WHERE id = $1
			`, mediaID, posterURL)
		}
	} else if errors.Is(err, os.ErrNotExist) && !seasonIsShowRoot {
		settings := r.deps.MetadataSettingsForLibrary(library)
		if metadata.NewMetadataFetcher(settings).ShouldWriteNFO() {
			posterPath := metadata.GetImagePath(
				filepath.Join(filepath.Dir(seasonPath), fmt.Sprintf("season-%02d", seasonNumber)),
				"poster", settings.StoreMode, r.deps.Config.MetadataCachePath)
			if _, statErr := os.Stat(posterPath); statErr != nil {
				posterPath = ""
			}
			if writeErr := metadata.WriteSeasonNFOFromDB(r.deps.DB, mediaID, seasonNumber, seasonPath, posterPath); writeErr != nil {
				logbuffer.Log("warn", "backend", fsdiag.WriteError("write season NFO", seasonPath, writeErr))
			}
		}
	}

	return seasonID, nil
}

func (r *Scanner) processTVSeason(ctx context.Context, library *models.Library, showTitle string, seriesID, mediaID uuid.UUID, seasonNumber int, seasonPath string, seasonIsShowRoot bool, logf jobLogger, known map[string]knownMediaFile, pending *[]pendingEpisodeFetch) (seasonScanResult, error) {
	entries, err := scanReadDir(ctx, seasonPath)
	if err != nil {
		return seasonScanResult{}, err
	}

	listed := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		listed[entry.Name()] = struct{}{}
	}
	var names []string
	for _, entry := range entries {
		if !entryIsDir(seasonPath, entry) && mediatype.ShouldIndex("tv", filepath.Join(seasonPath, entry.Name())) {
			names = append(names, entry.Name())
		}
	}
	later := r.laterEpisodeParts(seasonPath, names, known)
	for _, part := range later {
		relative := r.deps.RelativeFromMediaRoot(part.path)
		if kf, ok := known[relative]; ok {
			kf.laterPart = true
			known[relative] = kf
		}
	}
	files := &episodeFolder{path: seasonPath, listed: listed}
	unfiled := false
	for _, name := range names {
		if _, isLater := later[name]; isLater {
			continue
		}
		files.names = append(files.names, name)
		unfiled = unfiled || !known[r.deps.RelativeFromMediaRoot(filepath.Join(seasonPath, name))].hasEpisode
	}
	// Contradicting sidecars always leave a file without an episode, so a settled folder costs no reads
	if unfiled {
		files.compareSidecars()
	}
	result := seasonScanResult{}
	var firstErr error
	seasons := map[int]uuid.UUID{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if entryIsDir(seasonPath, entry) {
			continue
		}
		if strings.EqualFold(entry.Name(), "season.nfo") {
			continue
		}
		fullPath := filepath.Join(seasonPath, entry.Name())
		if _, isLater := later[entry.Name()]; isLater || !mediatype.ShouldIndex("tv", fullPath) {
			continue
		}
		fileSeason := seasonNumber
		if seasonIsShowRoot {
			if n, ok := seasonFromEpisodeFilename(entry.Name()); ok {
				fileSeason = n
			}
		}
		seasonID, ok := seasons[fileSeason]
		if !ok {
			seasonID, err = r.ensureTVSeason(library, seriesID, mediaID, fileSeason, seasonPath, seasonIsShowRoot)
			if err != nil {
				return result, err
			}
			seasons[fileSeason] = seasonID
		}
		added, err := r.processTVEpisode(ctx, library, showTitle, mediaID, seasonID, fileSeason, fullPath, files, logf, known, pending)
		if err != nil {
			if errors.Is(err, errNoEpisodeNumber) {
				result.unnamed++
				if result.firstUnnamed == "" {
					result.firstUnnamed = fullPath
				}
				tally := scanTallyOf(ctx)
				tally.unnumbered = append(tally.unnumbered, r.deps.RelativeFromMediaRoot(fullPath))
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", fullPath, err)
			}
			logf.Warnf("Failed episode %s: %v", fullPath, err)
			scanTallyOf(ctx).failed++
			continue
		}
		if added {
			result.episodes++
		}
	}

	// Later parts wait for the first one, since they follow the episode it holds
	for _, name := range names {
		part, isLater := later[name]
		if !isLater {
			continue
		}
		if err := r.indexEpisodePart(ctx, mediaID, part, logf, known); err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			scanTallyOf(ctx).failed++
			logf.Warnf("Could not index %s as part %d of its episode: %v", part.path, part.number, err)
		}
	}

	for _, seasonID := range seasons {
		if err := refreshSeasonCounts(r.deps.DB, "id", seasonID); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return result, firstErr
}

// folder is nil when the caller does not know the files beside this one, which costs a stat per still instead
func (r *Scanner) processTVEpisode(ctx context.Context, library *models.Library, showTitle string, seriesMediaID, seasonID uuid.UUID, seasonNumber int, episodePath string, folder *episodeFolder, logf jobLogger, known map[string]knownMediaFile, pending *[]pendingEpisodeFetch) (bool, error) {
	relativeFilePath := r.deps.RelativeFromMediaRoot(episodePath)
	fileInfo, statErr := os.Stat(episodePath)
	if kf, ok := known[relativeFilePath]; ok && kf.mediaID == seriesMediaID && kf.hasEpisode && kf.probed && statErr == nil && kf.unchanged(fileInfo.Size(), fileInfo.ModTime().Unix()) && !folder.goesByName() && !r.anyStillGone(kf.stills, filepath.Dir(episodePath), folder.listing()) {
		return false, nil
	}

	episodeNFOPath := strings.TrimSuffix(episodePath, filepath.Ext(episodePath)) + ".nfo"
	metas, err := metadata.ReadEpisodeNFO(episodeNFOPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		logf.Debugf("Invalid episode nfo %s: %v", episodeNFOPath, err)
	}

	episodeNumbers := parseEpisodeNumbers(metas, episodePath)
	if fromName := filenameEpisodeNumbers(episodePath); len(fromName) > 0 && !slices.Equal(episodeNumbers, fromName) && folder.compareSidecars() {
		logf.Debugf("%s goes by its filename, since the NFO files of its folder give one number to different episodes", episodePath)
		episodeNumbers, metas = fromName, nil
	}
	var pluginEpisodeTitle string
	if parser, ok := pluginNameParser(library); ok {
		if parsed, matched := parser.ParseEpisode(episodePath); matched {
			if parsed.Episode > 0 {
				episodeNumbers = mergeEpisodeNumbers(filenameEpisodeNumbers(episodePath), parsed.Episode)
			}
			pluginEpisodeTitle = parsed.Title
			if parsed.Season > 0 && parsed.Season != seasonNumber {
				logf.Debugf("Plugin scanner suggested season %d for %s, keeping folder-derived season %d", parsed.Season, episodePath, seasonNumber)
			}
		}
	}
	if len(episodeNumbers) == 0 {
		return false, errNoEpisodeNumber
	}
	// An NFO or plugin number that lands on an episode another file is named for describes that file, so the filename decides and the NFO is not trusted
	if fromName := filenameEpisodeNumbers(episodePath); len(fromName) > 0 && !slices.Equal(episodeNumbers, fromName) {
		for _, n := range episodeNumbers {
			slot, err := readEpisodeSlot(r.deps.DB, seasonID, n)
			if err != nil || !slot.path.Valid || slot.path.String == relativeFilePath || !namedForEpisode(slot.path.String, n) {
				continue
			}
			if _, present := r.presentSlotFile(slot); present {
				logf.Infof("%s states episode %d, which %s is named for, so it keeps the episode its own filename names", episodePath, n, slot.path.String)
				episodeNumbers, metas, pluginEpisodeTitle = fromName, nil, ""
				break
			}
		}
	}

	fileTitle := episodeTitleFromFile(showTitle, episodePath)

	kf, wasKnown := known[relativeFilePath]
	settled := wasKnown && kf.probed && statErr == nil && kf.unchanged(fileInfo.Size(), fileInfo.ModTime().Unix())
	file := slotFile{path: episodePath, created: time.Now()}
	if fileInfo != nil {
		file.size = fileInfo.Size()
	}
	if wasKnown {
		file.created = kf.created.Time
	}
	readable := !settled || !kf.unreadable
	if !settled && statErr == nil && r.wouldReplacePresentFile(seasonID, episodeNumbers, file, relativeFilePath, known) {
		// Nothing gives up a file that plays for one that turns out broken, so the new one is read first
		if err := r.readBeforeReplacing(ctx, seriesMediaID, episodePath, fileInfo, known); err != nil {
			if ctx.Err() != nil {
				return false, err
			}
			readable = false
			scanTallyOf(ctx).failed++
			logf.Warnf("Could not read %s, the file it would replace stays: %v", episodePath, err)
		}
		settled = true
	}
	tally := scanTallyOf(ctx)
	changedInPlace := wasKnown && kf.probed && kf.fileSize.Valid && statErr == nil && !kf.unchanged(fileInfo.Size(), fileInfo.ModTime().Unix())
	locked := r.mediaMetadataLocked(seriesMediaID)
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	mediaFileID, err := r.ensureSeriesMediaFile(tx, seriesMediaID, episodePath, fileInfo, known)
	if err != nil {
		return false, err
	}

	var queued []pendingEpisodeFetch
	var writeNFO []uuid.UUID
	added := false
	linked := false
	tallied := false
	joins := false
	for _, episodeNumber := range episodeNumbers {
		statedTitle := pluginEpisodeTitle
		overview := ""
		var stillURL, thumbURL *string
		var airDate, dateAdded *time.Time
		durationMinutes := 0
		if meta := episodeDocFor(metas, episodeNumber); meta != nil {
			dateAdded = meta.DateAdded
			if statedTitle == "" {
				statedTitle = metadata.SanitizeEpisodeTitle(showTitle, meta.Title)
			}
			overview = firstNonEmpty(meta.Plot, "")
			stillURL = r.deps.AssetURLFromPath(filepath.Dir(episodePath), meta.Poster)
			// Matinee writes the still of its own episode NFO as thumb. A provider URL in that element names no file and resolves to nil
			thumbURL = r.deps.AssetURLFromPath(filepath.Dir(episodePath), meta.Thumb)
			airDate = metadata.ParseReleaseDate(meta.Aired)
			durationMinutes = parseIntSafe(meta.Runtime)
		}
		if day, ok := metadata.FilenameAirDate(filepath.Base(episodePath)); ok && airDate == nil {
			airDate = &day
		}
		title := firstNonEmpty(statedTitle, fileTitle)
		var episodeID uuid.UUID
		createdRow := false
		rowTitle, rowOverview := title, overview
		staleStill := false
		slot, err := readEpisodeSlot(tx, seasonID, episodeNumber)
		if err == nil && folder.goesByName() && slot.fileID.UUID != mediaFileID && namedApart(slot.path.String, episodePath) {
			// The row was filled for the episode its file is named for, so none of it describes this one
			if _, err := tx.Exec(`DELETE FROM tv_episodes WHERE id = $1`, slot.episodeID); err != nil {
				return false, err
			}
			err = sql.ErrNoRows
		}

		switch err {
		case sql.ErrNoRows:
			episodeID = uuid.New()
			still := stillURL
			if still == nil {
				still = thumbURL
			}
			// Filing a known file under another number is no new arrival, so the row keeps the day of the file
			_, err = tx.Exec(`
				INSERT INTO tv_episodes (
					id, season_id, episode_number, title, overview, still_url,
					air_date, duration_minutes, file_path, media_file_id, created_at
				) VALUES (
					$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,COALESCE($11, NOW())
				)
			`, episodeID, seasonID, episodeNumber, title, overview, still, airDate, nullableInt(durationMinutes), relativeFilePath, mediaFileID, kf.created)
			if err != nil {
				return false, err
			}
			added = true
			createdRow = true
		case nil:
			episodeID = slot.episodeID
			if slot.fileID.Valid && slot.fileID.UUID != mediaFileID {
				holder, present := r.presentSlotFile(slot)
				joins = present && known[slot.path.String].laterPart
				if present && !joins && (!readable || !takesEpisodeSlot(file, holder, episodeNumber)) {
					say := logf.Infof
					if wasKnown {
						say = logf.Debugf
					}
					say("%s and %s both claim S%02dE%02d, keeping %s", episodePath, slot.path.String, seasonNumber, episodeNumber, slot.path.String)
					continue
				}
				if joins {
					logf.Infof("%s is the first part of S%02dE%02d, in front of %s", episodePath, seasonNumber, episodeNumber, slot.path.String)
				} else {
					if !tallied {
						tallied = true
						tally.replacedBy(slot.fileID.UUID, false)
					}
					logf.Infof("%s replaces %s as S%02dE%02d", episodePath, slot.path.String, seasonNumber, episodeNumber)
				}
				if _, err := tx.Exec(`DELETE FROM tv_episode_parts WHERE episode_id = $1`, slot.episodeID); err != nil {
					return false, err
				}
			}
			still := stillURL
			// The thumb only fills a row that holds no live still, so one picked in the editor outlives a rescan
			if still == nil && thumbURL != nil && (slot.still.String == "" || r.assetMissing(slot.still.String)) {
				still = thumbURL
			}
			next := slot.merged(statedTitle, fileTitle, overview, still, airDate, durationMinutes, locked)
			// Stills beside the media go with the file they were named after, so a dead one is cleared for the fill to fetch again
			if still == nil && slot.still.Valid && r.assetMissing(slot.still.String) {
				next.still = sql.NullString{}
				staleStill = true
			}
			rowTitle, rowOverview = next.title.String, next.overview.String
			if next != slot.episodeValues || slot.path.String != relativeFilePath || slot.fileID.UUID != mediaFileID {
				if _, err := tx.Exec(`
					UPDATE tv_episodes
					SET title = $2, overview = $3, still_url = $4, air_date = $5, duration_minutes = $6,
					    file_path = $7, media_file_id = $8, updated_at = NOW()
					WHERE id = $1
				`, episodeID, next.title, next.overview, next.still, next.airDate, next.duration, relativeFilePath, mediaFileID); err != nil {
					return false, err
				}
			}
		default:
			return false, err
		}
		if err := setDateAdded(tx, "tv_episodes", episodeID, dateAdded); err != nil {
			return false, err
		}
		linked = true

		if _, err := tx.Exec(`
			DELETE FROM tv_episodes
			WHERE file_path = $1 AND season_id <> $2
			  AND season_id IN (
				SELECT id FROM tv_seasons WHERE series_id =
					(SELECT series_id FROM tv_seasons WHERE id = $2)
			)
		`, relativeFilePath, seasonID); err != nil {
			return false, err
		}

		if pending != nil && (rowTitle == "" || rowOverview == "" || staleStill) {
			queued = append(queued, pendingEpisodeFetch{
				episodeID:     episodeID,
				seasonNumber:  seasonNumber,
				episodeNumber: episodeNumber,
				episodePath:   episodePath,
			})
		} else if createdRow {
			writeNFO = append(writeNFO, episodeID)
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM tv_episodes WHERE media_file_id = $1 AND season_id = $2 AND episode_number NOT IN `+database.In(3, len(episodeNumbers)),
		database.Expand([]any{mediaFileID, seasonID}, episodeNumbers)...); err != nil {
		return false, err
	}
	if linked {
		if err := claimFile(ctx, tx, mediaFileID); err != nil {
			return false, err
		}
		if _, err := tx.Exec(`DELETE FROM tv_episode_parts WHERE media_file_id = $1`, mediaFileID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	switch {
	case (added || joins) && !wasKnown:
		tally.added++
	case changedInPlace && !tallied:
		tally.replaced++
	}
	if !settled {
		if probed, err := r.probeAndStoreTracks(ctx, mediaFileID, episodePath); err != nil {
			if !probed && ctx.Err() == nil {
				r.updateMediaTracks(mediaFileID, firstEpisodeDoc(metas))
				tally.failed++
				logf.Warnf("Could not read %s: %v", episodePath, err)
			} else {
				return added, err
			}
		}
	}
	if pending != nil {
		*pending = append(*pending, queued...)
	}
	for _, episodeID := range writeNFO {
		r.deps.WriteEpisodeNFOFromDB(episodeID)
	}
	if wasKnown {
		kf.mediaID = seriesMediaID
		kf.hasEpisode = linked
		known[relativeFilePath] = kf
	}
	return added, nil
}

// Sidecar stills sit beside their episode, so the folder listing answers for them without a stat
func (r *Scanner) anyStillGone(stills []string, dir string, listed map[string]struct{}) bool {
	for _, still := range stills {
		path := metadata.AssetPathFromURL(still)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.deps.Config.MediaPath, path)
		}
		if listed != nil && filepath.Dir(path) == filepath.Clean(dir) {
			if _, ok := listed[filepath.Base(path)]; !ok {
				return true
			}
			continue
		}
		if r.assetMissing(still) {
			return true
		}
	}
	return false
}

type episodeValues struct {
	title    sql.NullString
	overview sql.NullString
	still    sql.NullString
	airDate  sql.NullTime
	duration sql.NullInt64
}

type episodeSlot struct {
	episodeValues
	episodeID uuid.UUID
	fileID    uuid.NullUUID
	path      sql.NullString
	added     sql.NullTime
}

func readEpisodeSlot(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, seasonID uuid.UUID, episode int) (episodeSlot, error) {
	var slot episodeSlot
	err := q.QueryRow(`
		SELECT te.id, te.media_file_id, mf.file_path, mf.created_at, te.title, te.overview, te.still_url, te.air_date, te.duration_minutes
		FROM tv_episodes te
		LEFT JOIN media_files mf ON mf.id = te.media_file_id
		WHERE te.season_id = $1 AND te.episode_number = $2
	`, seasonID, episode).Scan(&slot.episodeID, &slot.fileID, &slot.path, &slot.added, &slot.title, &slot.overview, &slot.still, &slot.airDate, &slot.duration)
	if err == nil {
		slot.airDate.Time = slot.airDate.Time.UTC()
	}
	return slot, err
}

// Filenames only name an episode nobody named yet, so a swapped file keeps the provider's title and overview, and a locked series keeps every value it holds
func (slot episodeSlot) merged(statedTitle, fileTitle, overview string, still *string, airDate *time.Time, durationMinutes int, locked bool) episodeValues {
	next := slot.episodeValues
	switch {
	case statedTitle != "" && (next.title.String == "" || !locked):
		next.title = sql.NullString{String: statedTitle, Valid: true}
	case next.title.String == "" && fileTitle != "":
		next.title = sql.NullString{String: fileTitle, Valid: true}
	}
	if overview != "" && (next.overview.String == "" || !locked) {
		next.overview = sql.NullString{String: overview, Valid: true}
	}
	if still != nil {
		next.still = sql.NullString{String: *still, Valid: true}
	}
	if airDate != nil {
		next.airDate = sql.NullTime{Time: airDate.UTC(), Valid: true}
	}
	if durationMinutes > 0 {
		next.duration = sql.NullInt64{Int64: int64(durationMinutes), Valid: true}
	}
	return next
}

// False when the file holding the slot is gone from disk
func (r *Scanner) presentSlotFile(slot episodeSlot) (slotFile, bool) {
	if !slot.path.Valid {
		return slotFile{}, false
	}
	info, err := os.Stat(mediapath.Resolve(r.deps.Config.MediaPath, slot.path.String))
	if err != nil || !info.Mode().IsRegular() {
		return slotFile{}, false
	}
	return slotFile{path: slot.path.String, size: info.Size(), created: slot.added.Time}, true
}

func (r *Scanner) wouldReplacePresentFile(seasonID uuid.UUID, episodes []int, file slotFile, relative string, known map[string]knownMediaFile) bool {
	for _, episode := range episodes {
		slot, err := readEpisodeSlot(r.deps.DB, seasonID, episode)
		if err != nil || slot.path.String == relative || known[slot.path.String].laterPart {
			continue
		}
		if holder, present := r.presentSlotFile(slot); present && takesEpisodeSlot(file, holder, episode) {
			return true
		}
	}
	return false
}

func (r *Scanner) readBeforeReplacing(ctx context.Context, seriesMediaID uuid.UUID, path string, info os.FileInfo, known map[string]knownMediaFile) error {
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	fileID, err := r.ensureSeriesMediaFile(tx, seriesMediaID, path, info, known)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	size, mtime := sql.NullInt64{Int64: info.Size(), Valid: true}, sql.NullInt64{Int64: info.ModTime().Unix(), Valid: true}
	relative := r.deps.RelativeFromMediaRoot(path)
	kf, ok := known[relative]
	if !ok {
		kf = knownMediaFile{id: fileID, created: sql.NullTime{Time: time.Now(), Valid: true}}
	}
	kf.mediaID, kf.fileSize, kf.mtime = seriesMediaID, size, mtime
	known[relative] = kf
	_, err = r.probeAndStoreTracks(ctx, fileID, path)
	return err
}

func namedForEpisode(path string, episode int) bool {
	return slices.Contains(filenameEpisodeNumbers(path), episode)
}

func parseSeasonNumber(name string) int {
	if isSpecialsDirName(name) {
		return 0
	}
	if matches := seasonDirPattern.FindStringSubmatch(name); len(matches) == 3 {
		return parseIntSafe(matches[2])
	}
	if matches := metadata.SeasonEpisodePattern.FindStringSubmatch(name); len(matches) == 3 {
		return parseIntSafe(matches[1])
	}
	if matches := metadata.AltSeasonEpisodePattern.FindStringSubmatch(name); len(matches) == 3 {
		return parseIntSafe(matches[1])
	}
	if shortSeasonPattern.MatchString(strings.TrimSpace(name)) {
		return parseIntSafe(strings.TrimSpace(name)[1:])
	}
	if looksLikeYearOrResolution(name) {
		return 1
	}
	if n := parseIntSafe(strings.TrimLeftFunc(name, func(r rune) bool { return !('0' <= r && r <= '9') })); n > 0 && n <= maxBareSeasonNumber {
		return n
	}

	return 1
}

// Anything above it in a digits-only folder name is a year, a bitrate or some other tag
const maxBareSeasonNumber = 100

var yearOrResolutionPattern = regexp.MustCompile(`(?i)^\D*(?:(?:19|20)\d{2}|\d{3,4}p|\d{3,4}x\d{3,4})\b`)

func looksLikeYearOrResolution(name string) bool {
	return yearOrResolutionPattern.MatchString(strings.TrimSpace(name))
}

// Splits a show that keeps every file in its root folder into seasons
func seasonFromEpisodeFilename(name string) (int, bool) {
	if matches := metadata.SeasonEpisodePattern.FindStringSubmatch(name); len(matches) == 3 {
		return parseIntSafe(matches[1]), true
	}
	if matches := metadata.AltSeasonEpisodePattern.FindStringSubmatch(name); len(matches) == 3 {
		return parseIntSafe(matches[1]), true
	}
	if day, ok := metadata.FilenameAirDate(name); ok {
		return day.Year(), true
	}
	return 0, false
}

// The furthest a file reaches past its first episode, in a filename as in a sidecar
const maxEpisodeSpan = 20

// The episodes one document states, a single number or the range up to the end number Jellyfin and Emby write for a file with several
func statedEpisodes(meta metadata.EpisodeNFOData) []int {
	first, err := strconv.Atoi(strings.TrimSpace(meta.Episode))
	if err != nil || first < 0 {
		return nil
	}
	last := first
	if end, err := strconv.Atoi(strings.TrimSpace(meta.EpisodeEnd)); err == nil && end > first && end <= first+maxEpisodeSpan {
		last = end
	}
	episodes := make([]int, 0, last-first+1)
	for n := first; n <= last; n++ {
		episodes = append(episodes, n)
	}
	return episodes
}

// Several stated numbers are the episodes of the file unless the filename already spells out every one of them
func parseEpisodeNumbers(metas []metadata.EpisodeNFOData, filename string) []int {
	fromName := filenameEpisodeNumbers(filename)
	var stated []int
	for _, meta := range metas {
		for _, n := range statedEpisodes(meta) {
			if !slices.Contains(stated, n) {
				stated = append(stated, n)
			}
		}
	}
	switch len(stated) {
	case 0:
		return fromName
	case 1:
		return mergeEpisodeNumbers(fromName, stated[0])
	}
	for _, n := range stated {
		if !slices.Contains(fromName, n) {
			slices.Sort(stated)
			return stated
		}
	}
	return fromName
}

// The document that states the episode, or the only one of a sidecar that describes the whole file
func episodeDocFor(metas []metadata.EpisodeNFOData, episode int) *metadata.EpisodeNFOData {
	for i := range metas {
		if slices.Contains(statedEpisodes(metas[i]), episode) {
			return &metas[i]
		}
	}
	if len(metas) == 1 {
		return &metas[0]
	}
	return nil
}

func firstEpisodeDoc(metas []metadata.EpisodeNFOData) *metadata.EpisodeNFOData {
	if len(metas) == 0 {
		return nil
	}
	return &metas[0]
}

// Stated numbers inside the range the filename spells out keep the whole range, so a two-parter with an NFO gets both rows
func mergeEpisodeNumbers(fromName []int, stated int) []int {
	if slices.Contains(fromName, stated) {
		return fromName
	}
	return []int{stated}
}

// Episode zero is a real number here, because specials are filed as S00E00. A daily show counts month and day as one number
func filenameEpisodeNumbers(filename string) []int {
	base := filepath.Base(filename)
	if loc := metadata.SeasonEpisodePattern.FindStringSubmatchIndex(base); loc != nil {
		return episodesFrom(base, loc[4], loc[5], loc[1])
	}
	if matches := metadata.AltSeasonEpisodePattern.FindStringSubmatch(base); len(matches) == 3 {
		return []int{parseIntSafe(matches[2])}
	}
	if day, ok := metadata.FilenameAirDate(base); ok {
		return []int{int(day.Month())*100 + day.Day()}
	}
	if matches := episodeWordPattern.FindStringSubmatch(base); matches != nil {
		if n := parseIntSafe(matches[1]); n > 0 {
			return []int{n}
		}
	}
	if end := leadingEpisodeEnd(filename); end > 0 {
		return episodesFrom(base, 0, end, end)
	}
	if matches := episodeOnlyPattern.FindStringSubmatch(base); len(matches) == 2 {
		if n := parseIntSafe(matches[1]); n > 0 {
			return []int{n}
		}
	}
	return nil
}

// The episode at start and the ones the name adds behind tail, as in S01E01-E03
func episodesFrom(base string, start, end, tail int) []int {
	prev := parseIntSafe(base[start:end])
	episodes := []int{prev}
	for {
		m := multiEpisodeTailPattern.FindStringSubmatchIndex(base[tail:])
		if m == nil {
			return episodes
		}
		n := parseIntSafe(base[tail+m[2] : tail+m[3]])
		if n <= prev || n > prev+maxEpisodeSpan {
			return episodes
		}
		episodes = append(episodes, n)
		prev = n
		tail += m[1]
	}
}

// Where the number ends that a file in a season folder starts with. A year is none, and neither is the start of a show named 24
func leadingEpisodeEnd(path string) int {
	matches := leadingEpisodePattern.FindStringSubmatch(stemOf(path))
	if matches == nil || !isSeasonDirName(filepath.Base(filepath.Dir(path))) {
		return 0
	}
	n := parseIntSafe(matches[1])
	if n == 0 || (n >= 1900 && n < 2100) {
		return 0
	}
	show := leadingEpisodePattern.FindStringSubmatch(filepath.Base(filepath.Dir(filepath.Dir(path))))
	if show != nil && parseIntSafe(show[1]) == n {
		return 0
	}
	return len(matches[1])
}

func stemOf(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func isSeasonDirName(name string) bool {
	return isSpecialsDirName(name) || seasonDirPattern.MatchString(name) || shortSeasonPattern.MatchString(strings.TrimSpace(name))
}

// The title a filename leaves once the show and the number are taken off
func episodeTitleFromFile(showTitle, path string) string {
	stem := stemOf(path)
	title := metadata.SanitizeEpisodeTitle(showTitle, stem[leadingEpisodeEnd(path):])
	if day, ok := metadata.FilenameAirDate(stem); ok && title == "" {
		return day.Format("2006-01-02")
	}
	return title
}

func parseBoolString(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y":
		return true
	default:
		return false
	}
}

func nullableInt64FromString(value string) sql.NullInt64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return sql.NullInt64{}
	}
	if n, err := strconv.Atoi(value); err == nil {
		return sql.NullInt64{Int64: int64(n), Valid: true}
	}
	return sql.NullInt64{}
}

func (r *Scanner) updateMediaTracks(mediaFileID uuid.UUID, meta *metadata.EpisodeNFOData) {
	var audioRows []audioTrackRow
	var subtitleRows []subtitleTrackRow
	if meta != nil {
		for idx, audio := range meta.Audio {
			audioRows = append(audioRows, audioTrackRow{
				language: audio.Language,
				codec:    audio.Codec,
				channels: audio.Channels,
				bitrate:  nullableInt64FromString(audio.Bitrate),
				def:      parseBoolString(audio.Default),
				forced:   parseBoolString(audio.Forced),
				index:    idx,
			})
		}
		for idx, sub := range meta.Subtitles {
			subtitleRows = append(subtitleRows, subtitleTrackRow{
				language: sub.Language,
				codec:    sub.Codec,
				def:      parseBoolString(sub.Default),
				forced:   parseBoolString(sub.Forced),
				index:    idx,
			})
		}
	}
	// Nothing to put in their place, so whatever an earlier probe stored stays
	if len(audioRows) == 0 && len(subtitleRows) == 0 {
		return
	}
	r.replaceMediaTracks(mediaFileID, audioRows, subtitleRows)
}

func (r *Scanner) ensureSeriesMediaFile(tx *sql.Tx, mediaID uuid.UUID, absolutePath string, info os.FileInfo, known map[string]knownMediaFile) (uuid.UUID, error) {
	relative := r.deps.RelativeFromMediaRoot(absolutePath)

	if kf, ok := known[relative]; ok {
		if kf.mediaID != mediaID {
			if err := reparentSeriesFile(tx, kf, mediaID); err != nil {
				return uuid.Nil, err
			}
		}
		if info != nil {
			if _, err := syncKnownFileStat(tx, kf, info.Size(), info.ModTime().Unix()); err != nil {
				return uuid.Nil, err
			}
		}
		return kf.id, nil
	}

	if info == nil {
		var err error
		info, err = os.Stat(absolutePath)
		if err != nil {
			return uuid.Nil, err
		}
	}
	size := sql.NullInt64{Int64: info.Size(), Valid: true}
	mtime := sql.NullInt64{Int64: info.ModTime().Unix(), Valid: true}

	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(absolutePath)))
	var mimeValue sql.NullString
	if mimeType != "" {
		mimeValue.String = mimeType
		mimeValue.Valid = true
	}

	id := uuid.New()
	if _, err := tx.Exec(`
		INSERT INTO media_files (id, media_id, file_path, file_size, mtime, mime_type, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
	`, id, mediaID, relative, size, mtime, mimeValue); err != nil {
		return uuid.Nil, err
	}

	return id, nil
}

// Its episode rows go, and a show left empty is pruned with its list and tag memberships moved along
func reparentSeriesFile(tx *sql.Tx, kf knownMediaFile, mediaID uuid.UUID) error {
	if err := moveMediaFile(tx, kf.id, kf.mediaID, mediaID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tv_episodes WHERE media_file_id = $1`, kf.id); err != nil {
		return err
	}
	var remaining int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM media_files WHERE media_id = $1`, kf.mediaID).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		if err := copyMediaMemberships(tx, []uuid.UUID{kf.mediaID}, mediaID); err != nil {
			return err
		}
	}
	if _, err := pruneEmptySeries(tx, kf.mediaID); err != nil {
		return err
	}
	return nil
}

func (r *Scanner) FetchAndApplyTVMetadata(ctx context.Context, library *models.Library, mediaID uuid.UUID, showPath, title string, force, forceRemote bool) error {
	return fetchAndApplyTitle(r, ctx, library, mediaID, title, "TV", showPath, force, forceRemote,
		func(fetcher *metadata.MetadataFetcher) (*metadata.TVDetails, string, *metadata.LocalArtwork, error) {
			return fetcher.FetchTVMetadata(title, yearFromBasename(showPath), showPath)
		},
		func(apply *metadata.ApplyContext, details *metadata.TVDetails, provider string) error {
			return apply.ApplyTVDetails(mediaID, showPath, details, provider)
		})
}

func (r *Scanner) fetchAndApplyTVMetadataByID(ctx context.Context, library *models.Library, mediaID uuid.UUID, showPath string, tmdbID, tvdbID sql.NullInt64) error {
	return r.runMetadataFetch(ctx, mediaID, library, false, func(settings models.MetadataSettings, apply metadata.ApplyContext) error {
		var details *metadata.TVDetails
		var err error
		provider := "tmdb"
		if tmdbID.Valid {
			tmdb := metadata.TMDBFor(settings).WithContext(ctx)
			details, err = tmdb.GetTVDetails(strconv.FormatInt(tmdbID.Int64, 10))
		} else {
			provider = "tvdb"
			tvdb := metadata.NewTVDBProvider(settings.Providers.TVDBAPIKey, settings.Providers.TVDBPin, settings.ProviderLanguage).WithContext(ctx)
			details, err = tvdb.GetTVDetails(strconv.FormatInt(tvdbID.Int64, 10))
		}
		if err != nil {
			return err
		}
		if err := apply.ApplyTVDetails(mediaID, showPath, details, provider); err != nil {
			r.deps.LogDebug("Failed to apply TV metadata for %s: %v", mediaID, err)
			return err
		}
		return nil
	})
}
