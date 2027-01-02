// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Music and audiobook scanning, covering album discovery with multi-disc grouping, tag probing, album NFOs and cover extraction

package scanner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

var discSuffixPattern = regexp.MustCompile(`(?i)^(.*?)[\s._(\[-]*(?:` + metadata.DiscWordPattern + `)[\s._-]*([0-9]{1,2})[)\]]?$`)

func (r *Scanner) applyBookSeries(library *models.Library, mediaID uuid.UUID, albumDir string, roots map[string]bool) {
	folderSeries := artistDirHint(albumDir, roots)
	if folderSeries == "" {
		return
	}
	series := metadata.ResolveBookSeriesSpelling(r.deps.DB, library.ID, folderSeries)
	_, _ = r.deps.DB.Exec(`
		UPDATE media SET book_series = $2, updated_at = NOW()
		WHERE id = $1 AND book_series IS NULL
	`, mediaID, series)
	var title string
	_ = r.deps.DB.QueryRow(`SELECT title FROM media WHERE id = $1`, mediaID).Scan(&title)
	number := metadata.AudiobookEpisodeNumber(title)
	if number == 0 {
		number = metadata.AudiobookEpisodeNumber(trimSeriesPrefix(filepath.Base(albumDir), folderSeries))
	}
	if number > 0 {
		_, _ = r.deps.DB.Exec(`
			UPDATE media SET book_number = $2, updated_at = NOW()
			WHERE id = $1 AND book_number IS NULL
		`, mediaID, number)
	}
}

func trimSeriesPrefix(name, series string) string {
	if series != "" && len(name) >= len(series) && strings.EqualFold(name[:len(series)], series) {
		name = name[len(series):]
	}
	return strings.TrimLeft(name, " -._")
}

func (r *Scanner) backfillAlbumFolderHints(mediaID uuid.UUID, album musicAlbumUnit, roots map[string]bool) {
	artist := artistDirHint(album.dir, roots)
	_, folderYear := metadata.ParseAlbumFolderName(filepath.Base(album.dir))
	if artist == "" && folderYear == nil {
		return
	}
	if artist != "" {
		_, _ = r.deps.DB.Exec(`
			UPDATE media SET album_artist = COALESCE(NULLIF(album_artist, ''), $2), updated_at = NOW()
			WHERE id = $1
		`, mediaID, artist)
	}
	if folderYear != nil {
		_, _ = r.deps.DB.Exec(`
			UPDATE media SET release_date = COALESCE(release_date, $2), updated_at = NOW()
			WHERE id = $1
		`, mediaID, fmt.Sprintf("%04d-01-01", *folderYear))
	}
}

func (r *Scanner) scanMusicLibrary(ctx context.Context, library *models.Library, logf jobLogger, report progressReporter) error {
	mediaType := mapLibraryMediaType(library.LibraryType)
	if mediaType == "audiobook" {
		r.healPlaceholderAuthors(library, logf)
	}
	var albumDirs []string
	seen := map[string]struct{}{}
	roots := r.libraryRootSet(library)
	scope := scanScopeOf(ctx)
	for _, libraryPath := range library.Paths {
		root := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			logf.Warnf("Skipping music root %s: %v", root, err)
			continue
		}
		for _, unit := range scope.dirs(root) {
			for _, dir := range r.collectMusicAlbumDirs(ctx, unit) {
				cleaned := filepath.Clean(dir)
				if _, exists := seen[cleaned]; exists {
					continue
				}
				seen[cleaned] = struct{}{}
				albumDirs = append(albumDirs, cleaned)
			}
		}
	}
	albums := groupSiblingDiscAlbums(albumDirs)
	dirSet := map[string]bool{}
	for _, dir := range albumDirs {
		dirSet[dir] = true
	}
	containerDirs := map[string]bool{}
	for _, dir := range albumDirs {
		for parent := filepath.Dir(dir); parent != "." && parent != string(filepath.Separator); parent = filepath.Dir(parent) {
			if dirSet[parent] {
				containerDirs[parent] = true
			}
			if roots[parent] {
				break
			}
		}
	}
	if len(containerDirs) > 0 {
		logf.Debugf("Skipping metadata lookups for %d collection folders that contain both files and album folders", len(containerDirs))
	}

	endDiscovery(ctx)
	known := r.loadKnownFiles(library.ID)
	lastScan := r.lastCompletedScan(library.ID)
	backfill := 0
	for path, kf := range known {
		if !kf.tagsScanned() && scope.coversRel(path) {
			backfill++
		}
	}
	if backfill > 0 {
		logf.Infof("Re-reading tags from %d existing tracks", backfill)
	}

	pool := newMetaFetchPool(ctx, logf)
	defer pool.wait()

	total := len(albums)
	newAlbums := 0
	newTracks := 0
	failed := 0
	logf.Infof("Found %d albums to index", total)

	for i, album := range albums {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil {
			progress := 0
			if total > 0 {
				progress = (i * 100) / total
			}
			report(progress, album.title)
		}

		tracks := r.listMusicFilesForAlbum(album)
		if len(tracks) == 0 {
			continue
		}

		albumTitle := album.title
		mediaID, created, err := r.ensureMusicAlbum(library, album, albumTitle)
		if err != nil {
			failed++
			scanTallyOf(ctx).failed++
			logf.Warnf("Failed to index album %s: %v", album.dir, err)
			continue
		}
		if created {
			newAlbums++
			logf.Debugf("Indexed album %s", albumTitle)
			r.emitMediaAdded(library, mediaID, albumTitle, mediaType)
		}
		if mediaType == "audiobook" {
			r.applyBookSeries(library, mediaID, album.dir, roots)
		}

		var tagged []audioFileTags
		discIdx := map[int]int{}
		for _, track := range tracks {
			if err := ctx.Err(); err != nil {
				return err
			}
			discIdx[track.disc]++
			added, tags, err := r.ensureMusicTrack(ctx, mediaID, track.path, discIdx[track.disc], track.disc, known, lastScan)
			if added {
				newTracks++
				scanTallyOf(ctx).added++
			}
			if err != nil {
				failed++
				scanTallyOf(ctx).failed++
				logf.Warnf("Failed to index track %s: %v", track.path, err)
				continue
			}
			if tags != nil {
				tagged = append(tagged, *tags)
			}
		}

		r.applyAlbumTags(ctx, library, mediaID, tracks, tagged, known)
		r.backfillAlbumFolderHints(mediaID, album, roots)

		if coverDir, cover := findAlbumCover(album); cover != "" {
			if url := r.deps.AssetURLFromPath(coverDir, cover); url != nil {
				r.applyFolderCover(mediaID, *url)
			}
		} else {
			r.extractEmbeddedAlbumCover(ctx, library, mediaID, tagged)
		}
		if art := metadata.DiscoverArtwork(album.dir); art.BackdropPath != "" {
			if url := r.deps.AssetURLFromPath(album.dir, art.BackdropPath); url != nil {
				_, _ = r.deps.DB.Exec(`
					UPDATE media SET backdrop_url = $2, updated_at = NOW()
					WHERE id = $1 AND COALESCE(backdrop_url, '') = ''
				`, mediaID, *url)
			}
		}

		// Loose files beside album folders are the leftovers of several releases, which nothing describes
		if containerDirs[album.dir] {
			continue
		}
		if !r.applyAlbumNFO(ctx, library, mediaID, album, created) {
			r.queueAlbumMetadataFetch(ctx, library, pool, mediaID, tracks[0].path, created, logf)
		}
	}

	if report != nil {
		report(99, "Fetching metadata...")
	}
	pool.wait()

	if err := r.cleanupMissingFiles(ctx, library, logf); err != nil {
		logf.Warnf("Could not finish missing-file cleanup, the indexed files are kept: %v", err)
	}
	// The heal passes look across the whole library and raise alerts, which a scan of a few folders must not repeat
	if scope == nil {
		r.healAudioLibrary(ctx, library, logf)
	}
	logf.Summaryf(failed, newAlbums+newTracks, "Scan summary: %d albums inspected, %d new albums, %d new tracks", total, newAlbums, newTracks)
	return nil
}

// Keeps a cover that still exists, so one chosen by hand or downloaded from a provider is not replaced on every scan
func (r *Scanner) applyFolderCover(mediaID uuid.UUID, coverURL string) {
	var current sql.NullString
	var locked, chosen bool
	if err := r.deps.DB.QueryRow(`SELECT poster_url, metadata_locked, poster_chosen FROM media WHERE id = $1`, mediaID).Scan(&current, &locked, &chosen); err != nil || locked {
		return
	}
	if current.Valid && current.String != "" && !r.assetMissing(current.String) && (chosen || current.String != coverURL) {
		return
	}
	// Chosen covers whose file is gone give way to the folder cover
	_, _ = r.deps.DB.Exec(`UPDATE media SET poster_url = $1, poster_chosen = FALSE, updated_at = NOW() WHERE id = $2`, coverURL, mediaID)
}

// The path is relative to the media root unless it points into the metadata cache
func (r *Scanner) assetMissing(assetURL string) bool {
	path := metadata.AssetPathFromURL(assetURL)
	if path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.deps.Config.MediaPath, path)
	}
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func (r *Scanner) applyAlbumNFO(ctx context.Context, library *models.Library, mediaID uuid.UUID, album musicAlbumUnit, created bool) bool {
	if r.mediaMetadataLocked(mediaID) {
		return true
	}
	nfoPath := metadata.FindAlbumNFO(album.dir)
	if nfoPath == "" {
		return false
	}
	data, err := metadata.ParseAlbumNFO(nfoPath)
	if err != nil {
		r.deps.LogDebug("album nfo: parse %s failed: %v", nfoPath, err)
		return false
	}
	// An audiobook without a known author has a sidecar without an artist, which still carries its ids, narrator and series
	if data.Details.Title == "" {
		return false
	}
	if s := strings.TrimSpace(data.Details.Series); s != "" {
		data.Details.Series = metadata.ResolveBookSeriesSpelling(r.deps.DB, library.ID, s)
	}
	artist := metadata.NormalizeAlbumArtist(data.Details.Artist)
	if metadata.IsPlaceholderAuthor(artist) {
		artist = ""
	}
	if _, err := r.deps.DB.Exec(`
		UPDATE media
		SET title = $2,
		    album_artist = CASE WHEN $3 != '' THEN $3 ELSE album_artist END,
		    release_date = COALESCE($4, release_date),
		    overview = COALESCE(NULLIF($5, ''), overview),
		    book_series = COALESCE(NULLIF($6, ''), book_series),
		    narrator = COALESCE(NULLIF($7, ''), narrator),
		    book_number = COALESCE(book_number, NULLIF($8, 0)),
		    metadata_locked = metadata_locked OR $9,
		    updated_at = NOW()
		WHERE id = $1
	`, mediaID, data.Details.Title, artist, data.Details.ReleaseDate, data.Details.Overview, data.Details.Series, data.Details.Narrator, metadata.AlbumSequenceNumber(data.Details.SeriesSequence), data.Locked); err != nil {
		r.deps.LogDebug("album nfo: apply %s failed: %v", nfoPath, err)
		return false
	}
	_ = setDateAdded(r.deps.DB, "media", mediaID, data.DateAdded)
	// The sidecar's ids only identify an album nothing has identified yet, so an identify done since is not undone
	if len(data.IDs) > 0 {
		var sets []string
		args := []any{mediaID}
		for _, c := range metadata.AlbumIDColumns {
			if id := data.IDs[c.Provider]; id != "" {
				args = append(args, id)
				sets = append(sets, fmt.Sprintf("%s = $%d", c.Column, len(args)))
			}
		}
		if _, err := r.deps.DB.Exec(`UPDATE media SET `+strings.Join(sets, ", ")+` WHERE id = $1 AND NOT `+metadata.AlbumHasIDSQL, args...); err != nil {
			r.deps.LogDebug("album nfo: apply ids of %s failed: %v", nfoPath, err)
		}
	}
	if len(data.Details.Genres) > 0 {
		if err := r.applyAlbumGenres(ctx, library, mediaID, data.Details.Genres); err != nil {
			r.deps.LogDebug("album nfo: apply genres failed: %v", err)
			return false
		}
	}
	// Later the row is the record, or a sidecar nobody rewrites puts back the image an admin replaced
	if created {
		apply := metadata.ApplyContext{Context: ctx, DB: r.deps.DB, AssetURL: r.deps.AssetURLFromPath}
		apply.ApplyLocalArtwork(mediaID, album.dir, &data.Artwork)
	}
	r.MarkMetadataAttempt(mediaID, nil)
	if data.Locked {
		return true
	}
	var complete bool
	_ = r.deps.DB.QueryRow(`SELECT `+MetadataMatchedSQL+` FROM media WHERE id = $1`, mediaID).Scan(&complete)
	return complete
}

func (r *Scanner) applyAlbumTags(ctx context.Context, library *models.Library, mediaID uuid.UUID, tracks []musicTrackFile, tagged []audioFileTags, known map[string]knownMediaFile) {
	if len(tagged) == 0 {
		return
	}
	// Albums locked by hand were curated, so file tags carry no more weight than a provider would
	var locked, identified bool
	if err := r.deps.DB.QueryRow(`SELECT metadata_locked, `+metadata.AlbumHasIDSQL+` FROM media WHERE id = $1`, mediaID).Scan(&locked, &identified); err != nil || locked {
		return
	}

	probed := map[string]struct{}{}
	albumArtist := ""
	for _, t := range tagged {
		probed[t.path] = struct{}{}
		if albumArtist == "" && t.albumArtist != "" {
			albumArtist = metadata.NormalizeAlbumArtist(t.albumArtist)
		}
	}
	if albumArtist == "" {
		artists := map[string]struct{}{}
		for _, t := range tagged {
			if t.artist != "" {
				artists[t.artist] = struct{}{}
			}
		}
		for _, track := range tracks {
			if _, ok := probed[track.path]; ok {
				continue
			}
			if kf, ok := known[r.deps.RelativeFromMediaRoot(track.path)]; ok && kf.artist.Valid && kf.artist.String != "" {
				artists[kf.artist.String] = struct{}{}
			}
		}
		albumArtist = albumArtistOf(artists)
	}

	tagTitle := ""
	if len(tagged) == len(tracks) && tagged[0].album != "" {
		tagTitle = tagged[0].album
		for _, t := range tagged[1:] {
			if t.album != tagTitle {
				tagTitle = ""
				break
			}
		}
	}

	year := 0
	for _, t := range tagged {
		if t.year > 0 && (year == 0 || t.year < year) {
			year = t.year
		}
	}

	updates := []string{"updated_at = NOW()"}
	args := []any{mediaID}
	// Identified albums keep the catalog's title and artist, so a retag must not rename them
	if !identified {
		if albumArtist != "" {
			updates = append(updates, fmt.Sprintf("album_artist = $%d", len(args)+1))
			args = append(args, albumArtist)
		}
		if tagTitle != "" {
			updates = append(updates, fmt.Sprintf("title = $%d", len(args)+1))
			args = append(args, tagTitle)
		}
		if releaseGroup := taggedReleaseGroup(tagged); releaseGroup != "" {
			updates = append(updates, fmt.Sprintf("musicbrainz_id = $%d", len(args)+1))
			args = append(args, releaseGroup)
		}
	}
	if year > 0 {
		updates = append(updates, fmt.Sprintf("release_date = COALESCE(release_date, $%d)", len(args)+1))
		args = append(args, fmt.Sprintf("%04d-01-01", year))
	}
	if len(updates) > 1 {
		query := fmt.Sprintf("UPDATE media SET %s WHERE id = $1", strings.Join(updates, ", "))
		if _, err := r.deps.DB.Exec(query, args...); err != nil {
			r.deps.LogDebug("album tags: update failed: %v", err)
		}
	}

	if err := r.applyAlbumGenres(ctx, library, mediaID, nil); err != nil {
		r.deps.LogDebug("album tags: apply genres failed: %v", err)
	}
}

// Empty names leave the tags alone to decide, and every track's stored tags count so one retagged track keeps the others
func (r *Scanner) applyAlbumGenres(ctx context.Context, library *models.Library, mediaID uuid.UUID, names []string) error {
	tagGenres, err := metadata.AlbumTagGenres(ctx, r.deps.DB, mediaID)
	if err != nil {
		return err
	}
	settings := r.deps.MetadataSettingsForLibrary(library)
	apply := r.deps.NewMetadataApplyContext(ctx, settings)
	if !strings.EqualFold(library.LibraryType, "audiobooks") {
		// Matinee writes the album NFO from the stored genres, so for music the tags it came from win
		if len(tagGenres) > 0 {
			return apply.ApplyGenres(mediaID, metadata.CleanMusicGenres(tagGenres), false)
		}
		return apply.ApplyGenres(mediaID, metadata.CleanMusicGenres(names), false)
	}
	// Audiobooks keep what their catalog and sidecar say, and a tag only adds to it
	stored, err := metadata.MediaGenreNames(ctx, r.deps.DB, mediaID)
	if err != nil {
		return err
	}
	all := append(append(stored, names...), tagGenres...)
	return apply.ApplyGenres(mediaID, metadata.LocalizeGenres(all, settings.ProviderLanguage, metadata.AudiobookGenres), false)
}

// The MusicBrainz release group every tagged track agrees on, "" when they name none or several
func taggedReleaseGroup(tagged []audioFileTags) string {
	releaseGroup := ""
	for _, t := range tagged {
		switch {
		case t.releaseGroupID == "":
		case releaseGroup == "":
			releaseGroup = t.releaseGroupID
		case releaseGroup != t.releaseGroupID:
			return ""
		}
	}
	return releaseGroup
}

// ffmpeg writes the bytes under whatever name it is given, so the codec decides
func attachedPicExtension(codec string) string {
	if strings.EqualFold(codec, "png") {
		return ".png"
	}
	return ".jpg"
}

func (r *Scanner) extractEmbeddedAlbumCover(ctx context.Context, library *models.Library, mediaID uuid.UUID, tagged []audioFileTags) {
	src := ""
	codec := ""
	for _, t := range tagged {
		if t.attachedPic {
			src = t.path
			codec = t.attachedPicCodec
			break
		}
	}
	if src == "" {
		return
	}
	var poster sql.NullString
	if err := r.deps.DB.QueryRow(`SELECT poster_url FROM media WHERE id = $1`, mediaID).Scan(&poster); err != nil || (poster.Valid && poster.String != "") {
		return
	}

	applyCtx := r.deps.NewMetadataApplyContext(ctx, r.deps.MetadataSettingsForLibrary(library))
	dest := metadata.ImagePathWithExt(
		metadata.GetImagePath(src, "poster", applyCtx.Settings.StoreMode, applyCtx.CacheDir),
		attachedPicExtension(codec),
	)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		r.deps.LogDebug("album cover: create directory failed: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := transcode.ExtractAttachedPicture(ctx, transcode.FFmpegBin, src, dest); err != nil {
		r.deps.LogDebug("album cover: %v", err)
		return
	}
	if url := r.deps.AssetURLFromPath(filepath.Dir(src), dest); url != nil {
		_, _ = r.deps.DB.Exec(`UPDATE media SET poster_url = $2, updated_at = NOW() WHERE id = $1`, mediaID, *url)
	}
}

func (r *Scanner) queueAlbumMetadataFetch(ctx context.Context, library *models.Library, pool *metaFetchPool, mediaID uuid.UUID, trackPath string, created bool, logf jobLogger) {
	if !LibraryMetadataLookupsEnabled(library) {
		return
	}
	var status string
	if err := r.deps.DB.QueryRow(`
		SELECT metadata_status FROM media WHERE id = $1
	`, mediaID).Scan(&status); err == nil {
		if !created && status != "pending" {
			return
		}
	} else if !created {
		return
	}
	pool.submit(func() {
		if err := r.FetchAndApplyAlbumMetadata(ctx, library, mediaID, trackPath, false, false); err != nil {
			var title string
			_ = r.deps.DB.QueryRow(`SELECT title FROM media WHERE id = $1`, mediaID).Scan(&title)
			logf.Debugf("No metadata match for album %s: %v", title, err)
		}
	})
}

// Linked directories count, and the set of resolved ones keeps a link loop finite
func (r *Scanner) collectMusicAlbumDirs(ctx context.Context, root string) []string {
	var albums []string
	visited := map[string]struct{}{}
	var walk func(dir string)
	walk = func(dir string) {
		if ctx.Err() != nil {
			return
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return
		}
		if _, seen := visited[resolved]; seen {
			return
		}
		visited[resolved] = struct{}{}
		entries, err := scanReadDir(ctx, dir)
		if err != nil {
			return
		}
		hasMusic := false
		var subdirs []string
		for _, entry := range entries {
			if entryIsDir(dir, entry) {
				if mediatype.IsIgnoredDir(entry.Name()) {
					continue
				}
				if _, isDisc := metadata.MatchDiscDir(entry.Name()); isDisc {
					if len(r.listMusicFilesInDir(filepath.Join(dir, entry.Name()))) > 0 {
						hasMusic = true
					}
					continue
				}
				subdirs = append(subdirs, entry.Name())
				continue
			}
			full := filepath.Join(dir, entry.Name())
			if mediatype.ShouldIndex("music", full) {
				hasMusic = true
			}
		}
		if hasMusic {
			albums = append(albums, dir)
		}
		for _, name := range subdirs {
			walk(filepath.Join(dir, name))
		}
	}
	walk(root)
	return albums
}

// Nested album folders make the files lying directly in it the leftovers of several releases
func (r *Scanner) albumDirHoldsAlbums(ctx context.Context, albumDir string) bool {
	entries, err := scanReadDir(ctx, albumDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entryIsDir(albumDir, entry) || mediatype.IsIgnoredDir(entry.Name()) {
			continue
		}
		if _, isDisc := metadata.MatchDiscDir(entry.Name()); isDisc {
			continue
		}
		if len(r.collectMusicAlbumDirs(ctx, filepath.Join(albumDir, entry.Name()))) > 0 {
			return true
		}
	}
	return false
}

type musicAlbumUnit struct {
	dir      string
	title    string
	discDirs map[int]string
}

// Splits a folder name into its album prefix and trailing disc number, so "Album (CD2)" yields "Album" and 2
func discSuffixBase(name string) (string, int, bool) {
	matches := discSuffixPattern.FindStringSubmatch(name)
	if matches == nil {
		return "", 0, false
	}
	base := strings.TrimRight(matches[1], " \t._-")
	if base == "" {
		return "", 0, false
	}
	return base, parseIntSafe(matches[2]), true
}

func perDiscTitle(existing, title string) bool {
	if _, ok := metadata.MatchDiscDir(existing); ok {
		return true
	}
	base, _, ok := discSuffixBase(existing)
	return ok && strings.EqualFold(base, title)
}

func groupSiblingDiscAlbums(dirs []string) []musicAlbumUnit {
	type candidate struct {
		dir  string
		disc int
	}
	byName := map[string]string{}
	for _, dir := range dirs {
		byName[dir] = dir
	}
	groups := map[string][]candidate{}
	groupBase := map[string]string{}
	memberKey := map[string]string{}
	for _, dir := range dirs {
		base, disc, ok := discSuffixBase(filepath.Base(dir))
		if !ok {
			continue
		}
		key := filepath.Dir(dir) + "\x00" + strings.ToLower(base)
		groups[key] = append(groups[key], candidate{dir: dir, disc: disc})
		groupBase[key] = base
		memberKey[dir] = key
	}

	merged := map[string]musicAlbumUnit{}
	consumed := map[string]struct{}{}
	for key, members := range groups {
		base := groupBase[key]
		parent := filepath.Dir(members[0].dir)
		primary, hasPrimary := byName[filepath.Join(parent, base)]
		if len(members) < 2 && !hasPrimary {
			continue
		}
		discs := map[int]string{}
		collision := false
		for _, m := range members {
			if _, dup := discs[m.disc]; dup || m.disc == 0 {
				collision = true
				break
			}
			discs[m.disc] = m.dir
		}
		if collision {
			continue
		}
		if !hasPrimary {
			low := members[0]
			for _, m := range members[1:] {
				if m.disc < low.disc {
					low = m
				}
			}
			primary = low.dir
			delete(discs, low.disc)
		}
		unit := musicAlbumUnit{dir: primary, title: base, discDirs: discs}
		merged[key] = unit
		consumed[primary] = struct{}{}
		for _, d := range discs {
			consumed[d] = struct{}{}
		}
	}

	var units []musicAlbumUnit
	emitted := map[string]struct{}{}
	for _, dir := range dirs {
		if key, ok := memberKey[dir]; ok {
			if unit, isMerged := merged[key]; isMerged {
				if _, done := emitted[key]; !done {
					emitted[key] = struct{}{}
					units = append(units, unit)
				}
				continue
			}
		}
		if _, taken := consumed[dir]; taken {
			continue
		}
		units = append(units, musicAlbumUnit{dir: dir, title: filepath.Base(dir)})
	}
	return units
}

type musicTrackFile struct {
	path string
	disc int
}

func (r *Scanner) listMusicFilesForAlbum(album musicAlbumUnit) []musicTrackFile {
	var tracks []musicTrackFile
	entries, err := os.ReadDir(album.dir)
	if err == nil {
		for _, entry := range entries {
			if entryIsDir(album.dir, entry) {
				disc, isDisc := metadata.MatchDiscDir(entry.Name())
				if !isDisc {
					continue
				}
				for _, sub := range r.listMusicFilesInDir(filepath.Join(album.dir, entry.Name())) {
					tracks = append(tracks, musicTrackFile{path: sub, disc: disc})
				}
				continue
			}
			full := filepath.Join(album.dir, entry.Name())
			if mediatype.ShouldIndex("music", full) {
				tracks = append(tracks, musicTrackFile{path: full})
			}
		}
	}
	for disc, dir := range album.discDirs {
		for _, sub := range r.listMusicFilesInDir(dir) {
			tracks = append(tracks, musicTrackFile{path: sub, disc: disc})
		}
	}
	sort.Slice(tracks, func(i, j int) bool {
		if tracks[i].disc != tracks[j].disc {
			return tracks[i].disc < tracks[j].disc
		}
		return tracks[i].path < tracks[j].path
	})
	return tracks
}

func (r *Scanner) listMusicFilesInDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var tracks []string
	for _, entry := range entries {
		if entryIsDir(dir, entry) {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		if mediatype.ShouldIndex("music", full) {
			tracks = append(tracks, full)
		}
	}
	sort.Strings(tracks)
	return tracks
}

// The folder and file name of the local art identify picks too, looked up in the album folder and then its disc folders
func findAlbumCover(album musicAlbumUnit) (string, string) {
	dirs := []string{album.dir}
	for _, dir := range album.discDirs {
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		if art := metadata.DiscoverArtwork(dir); art.PosterPath != "" {
			return dir, filepath.Base(art.PosterPath)
		}
	}
	return "", ""
}

func (r *Scanner) ensureMusicAlbum(library *models.Library, album musicAlbumUnit, title string) (uuid.UUID, bool, error) {
	mediaType := mapLibraryMediaType(library.LibraryType)
	memberDirs := []string{album.dir}
	for _, dir := range album.discDirs {
		memberDirs = append(memberDirs, dir)
	}
	exact := make([]string, 0, len(memberDirs))
	prefixes := make([]string, 0, len(memberDirs))
	for _, dir := range memberDirs {
		rel := strings.ReplaceAll(r.deps.RelativeFromMediaRoot(dir), "\\", "/")
		exact = append(exact, rel)
		prefixes = append(prefixes, database.PathPrefixPattern(rel))
	}

	var pathMatch strings.Builder
	pathMatch.WriteString("mf.file_path IN ")
	pathMatch.WriteString(database.In(3, len(exact)))
	args := database.Expand([]any{library.ID, mediaType}, exact)
	for i := range prefixes {
		fmt.Fprintf(&pathMatch, ` OR mf.file_path LIKE $%d ESCAPE '\'`, 3+len(exact)+i)
	}
	args = database.Expand(args, prefixes)

	var existingID uuid.UUID
	var existingTitle string
	err := r.deps.DB.QueryRow(`
		SELECT m.id, m.title FROM media m
		JOIN media_files mf ON mf.media_id = m.id
		WHERE m.library_id = $1
		  AND m.media_type = $2
		  AND (`+pathMatch.String()+`)
		ORDER BY m.created_at, m.id
		LIMIT 1
	`, args...).Scan(&existingID, &existingTitle)
	if err == nil {
		if existingTitle != title && perDiscTitle(existingTitle, title) {
			_, _ = r.deps.DB.Exec(`UPDATE media SET title = $2, updated_at = NOW() WHERE id = $1`, existingID, title)
		}
		_, _ = r.deps.DB.Exec(`UPDATE media SET media_type = $2, updated_at = NOW() WHERE id = $1 AND media_type IS DISTINCT FROM $2`, existingID, mediaType)
		return existingID, false, nil
	}
	if err != sql.ErrNoRows {
		return uuid.Nil, false, err
	}

	mediaID := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media (id, library_id, title, media_type, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW(), NOW())
	`, mediaID, library.ID, title, mediaType); err != nil {
		return uuid.Nil, false, err
	}
	return mediaID, true, nil
}

// Reuse the normal scan's probe and album rules for existing, unlocked tracks only
func (r *Scanner) refreshTrackTags(ctx context.Context, library *models.Library, logf jobLogger) error {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.media_id, mf.file_path, COALESCE(mf.track_number, 0), COALESCE(mf.disc_number, 0)
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE m.library_id = $1 AND m.metadata_locked = FALSE AND mf.missing_since IS NULL
		ORDER BY mf.media_id, mf.disc_number, mf.track_number, mf.file_path`, library.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type track struct {
		musicTrackFile
		number int
	}
	albums := make(map[uuid.UUID][]track)
	for rows.Next() {
		var id uuid.UUID
		var file track
		if err := rows.Scan(&id, &file.path, &file.number, &file.disc); err != nil {
			return err
		}
		file.path = mediapath.Resolve(r.deps.Config.MediaPath, file.path)
		albums[id] = append(albums[id], file)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	known := r.loadKnownFiles(library.ID)
	for id, files := range albums {
		tracks := make([]musicTrackFile, 0, len(files))
		var tagged []audioFileTags
		for _, file := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			tracks = append(tracks, file.musicTrackFile)
			kf, ok := known[r.deps.RelativeFromMediaRoot(file.path)]
			if !ok || kf.mediaID != id {
				continue
			}
			// Check existing lyrics files even when their edit predates the last library scan
			tags, err := r.refreshMusicTrack(ctx, kf, file.path, file.number, file.disc, time.Unix(0, 0))
			if err != nil {
				logf.Warnf("Cannot read tags for %s: %v", file.path, err)
				continue
			}
			if tags != nil {
				tagged = append(tagged, *tags)
			}
		}
		r.applyAlbumTags(ctx, library, id, tracks, tagged, known)
	}
	return ctx.Err()
}

func (r *Scanner) refreshMusicTrack(ctx context.Context, kf knownMediaFile, path string, trackNum, discNum int, lastScan time.Time) (*audioFileTags, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if kf.unchanged(info.Size(), info.ModTime().Unix()) && kf.tagsScanned() {
		if !kf.lyricsProbed || lyricsSidecarChangedSince(path, lastScan) {
			r.backfillTrackAudioExtras(ctx, kf.id, path)
		}
		return nil, nil
	}
	return r.probeAudioTags(ctx, kf.id, path, trackNum, discNum, info)
}

func (r *Scanner) ensureMusicTrack(ctx context.Context, mediaID uuid.UUID, path string, trackNum, discNum int, known map[string]knownMediaFile, lastScan time.Time) (bool, *audioFileTags, error) {
	cleaned := filepath.Clean(path)
	relativePath := r.deps.RelativeFromMediaRoot(cleaned)

	if kf, ok := known[relativePath]; ok {
		if kf.mediaID != mediaID {
			if err := r.reparentMusicTrack(ctx, kf, mediaID); err != nil {
				return false, nil, err
			}
			kf.mediaID = mediaID
			known[relativePath] = kf
		}
		tags, err := r.refreshMusicTrack(ctx, kf, cleaned, trackNum, discNum, lastScan)
		return false, tags, err
	}

	fileInfo, err := os.Stat(cleaned)
	if err != nil {
		return false, nil, err
	}
	trackTitle := guessTitleFromFilename(filepath.Base(cleaned))
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(cleaned)))
	var mimeValue sql.NullString
	if mimeType != "" {
		mimeValue.String = mimeType
		mimeValue.Valid = true
	}

	mediaFileID := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_files (id, media_id, file_path, title, track_number, disc_number, file_size, mtime, mime_type, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW())
	`, mediaFileID, mediaID, relativePath, trackTitle, trackNum, nullableInt(discNum), fileInfo.Size(), fileInfo.ModTime().Unix(), mimeValue); err != nil {
		return false, nil, err
	}

	tags, err := r.probeAudioTags(ctx, mediaFileID, cleaned, trackNum, discNum, fileInfo)
	return true, tags, err
}

func (r *Scanner) reparentMusicTrack(ctx context.Context, kf knownMediaFile, mediaID uuid.UUID) error {
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := copyMediaMemberships(tx, []uuid.UUID{kf.mediaID}, mediaID); err != nil {
		return err
	}
	if err := moveMediaFile(tx, kf.id, kf.mediaID, mediaID); err != nil {
		return err
	}
	return tx.Commit()
}

type audioFileTags struct {
	path             string
	title            string
	artist           string
	albumArtist      string
	album            string
	genres           []string
	year             int
	track            int
	disc             int
	duration         int
	attachedPic      bool
	attachedPicCodec string
	lyrics           string
	trackGain        *float64
	albumGain        *float64
	isrc             string
	releaseGroupID   string
}

func audioExtrasFromTags(path string, tags map[string]string) (string, *float64, *float64) {
	lyrics := metadata.ReadLyricsSidecar(path)
	if lyrics == "" {
		lyrics = musicTag(tags, "lyrics", "LYRICS", "unsyncedlyrics", "UNSYNCEDLYRICS", "USLT")
	}
	if lyrics == "" {
		lyrics = musicTagPrefix(tags, "lyrics-")
	}
	lyrics = metadata.NormalizeLyrics(lyrics)
	trackGain := parseReplayGain(musicTag(tags, "replaygain_track_gain", "REPLAYGAIN_TRACK_GAIN"))
	albumGain := parseReplayGain(musicTag(tags, "replaygain_album_gain", "REPLAYGAIN_ALBUM_GAIN"))
	return lyrics, trackGain, albumGain
}

func (r *Scanner) probeAudioTags(ctx context.Context, mediaFileID uuid.UUID, path string, fallbackTrack, fallbackDisc int, fileInfo os.FileInfo) (*audioFileTags, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := transcode.ProbeInBackground(ctx, transcode.FFprobeBin, path)
	if err != nil {
		return nil, err
	}

	tags := &audioFileTags{
		path:        path,
		title:       musicTag(info.Tags, "title", "TITLE"),
		artist:      musicTag(info.Tags, "artist", "ARTIST"),
		albumArtist: musicTag(info.Tags, "album_artist", "albumartist", "ALBUMARTIST"),
		album:       musicTag(info.Tags, "album", "ALBUM"),
		genres:      metadata.CleanMusicGenres([]string{musicTag(info.Tags, "genre", "GENRE")}),
		year:        parseMusicYear(musicTag(info.Tags, "date", "DATE", "year", "YEAR")),
		track:       parseMusicTrackNumber(musicTag(info.Tags, "track", "TRACK", "tracknumber", "TRACKNUMBER")),
		disc:        parseMusicTrackNumber(musicTag(info.Tags, "disc", "DISC", "discnumber", "DISCNUMBER")),
		duration:    int(info.Duration),
		isrc:        metadata.NormalizeISRC(musicTag(info.Tags, "isrc", "ISRC", "TSRC")),
		// Pickers write the release group under three spellings, and musicTag folds case for the rest
		releaseGroupID: musicTag(info.Tags, "musicbrainz_releasegroupid", "MusicBrainz Release Group Id", "MUSICBRAINZ_RELEASEGROUPID"),
	}
	for _, s := range info.Streams {
		if s.AttachedPic {
			tags.attachedPic = true
			tags.attachedPicCodec = s.CodecName
			break
		}
	}
	if tags.track == 0 {
		tags.track = fallbackTrack
	}
	if tags.disc == 0 {
		tags.disc = fallbackDisc
	}
	tags.lyrics, tags.trackGain, tags.albumGain = audioExtrasFromTags(path, info.Tags)
	genres, _ := json.Marshal(append([]string{}, tags.genres...))

	// Persist the signature with the tags so a failed probe will be retried on the next scan
	title := tags.title
	if title == "" {
		title = guessTitleFromFilename(filepath.Base(path))
	}
	_, err = r.deps.DB.ExecContext(ctx, `
		UPDATE media_files
		SET title = $2, file_size = $12, mtime = $13,
		    artist = $3,
		    track_number = $4,
		    disc_number = $5,
		    duration_seconds = NULLIF($6, 0),
		    `+localLyricsSQL(7)+`,
		    lyrics_fetched_at = CASE WHEN $7 <> '' THEN NULL ELSE lyrics_fetched_at END,
		    replaygain_track_gain = $8,
		    replaygain_album_gain = $9,
		    genres = $10,
		    isrc = $11
		WHERE id = $1
	`, mediaFileID, title, tags.artist, tags.track, nullableInt(tags.disc), tags.duration,
		tags.lyrics, nullableFloat(tags.trackGain), nullableFloat(tags.albumGain), string(genres), tags.isrc, fileInfo.Size(), fileInfo.ModTime().Unix())
	if err != nil {
		return nil, err
	}
	return tags, nil
}

func (r *Scanner) backfillTrackAudioExtras(ctx context.Context, mediaFileID uuid.UUID, path string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := transcode.ProbeInBackground(ctx, transcode.FFprobeBin, path)
	if err != nil || info == nil {
		return
	}
	lyrics, trackGain, albumGain := audioExtrasFromTags(path, info.Tags)
	_, _ = r.deps.DB.Exec(`
		UPDATE media_files
		SET `+localLyricsSQL(2)+`, replaygain_track_gain = $3, replaygain_album_gain = $4
		WHERE id = $1
	`, mediaFileID, lyrics, nullableFloat(trackGain), nullableFloat(albumGain))
}

// Local words take precedence, but an absent or unreadable sidecar never clears stored lyrics
func localLyricsSQL(arg int) string {
	value := fmt.Sprintf("$%d", arg)
	return fmt.Sprintf(`lyrics = CASE WHEN %[1]s = '' THEN COALESCE(lyrics, '') ELSE %[1]s END,
		    lyrics_source = CASE WHEN %[1]s = '' OR %[1]s = lyrics THEN lyrics_source ELSE 'local' END`, value)
}

func musicTag(tags map[string]string, keys ...string) string {
	for _, key := range keys {
		if value, ok := tags[key]; ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	for tagKey, value := range tags {
		for _, key := range keys {
			if strings.EqualFold(tagKey, key) && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func musicTagPrefix(tags map[string]string, prefix string) string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.ToLower(keys[i]) < strings.ToLower(keys[j]) })
	for _, k := range keys {
		if strings.HasPrefix(strings.ToLower(k), prefix) {
			if value := strings.TrimSpace(tags[k]); value != "" {
				return value
			}
		}
	}
	return ""
}

// Parses ReplayGain tag values like "-8.97 dB", "+1.2 dB" or "-3.5"
func parseReplayGain(value string) *float64 {
	value = strings.TrimSpace(value)
	if v := strings.ToLower(value); strings.HasSuffix(v, "db") {
		value = strings.TrimSpace(value[:len(value)-2])
	}
	if value == "" {
		return nil
	}
	gain, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return nil
	}
	return &gain
}

// When the previous scan of the library finished, or the zero time when none has
func (r *Scanner) lastCompletedScan(libraryID uuid.UUID) time.Time {
	var completed sql.NullTime
	_ = r.deps.DB.QueryRow(`
		SELECT MAX(completed_at) FROM library_jobs
		WHERE library_id = $1 AND job_type = 'scan' AND status = 'completed' AND payload->>'paths' IS NULL
	`, libraryID).Scan(&completed)
	if !completed.Valid {
		return time.Time{}
	}
	return completed.Time
}

// Unchanged tracks keep their stored lyrics, so a sidecar written after the last completed scan is the one staleness signal
func lyricsSidecarChangedSince(trackPath string, lastScan time.Time) bool {
	if lastScan.IsZero() {
		return false
	}
	info, err := os.Stat(metadata.LyricsSidecarPath(trackPath))
	return err == nil && !info.IsDir() && info.ModTime().After(lastScan)
}

func nullableFloat(value *float64) sql.NullFloat64 {
	if value == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *value, Valid: true}
}

func parseMusicTrackNumber(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if before, _, ok := strings.Cut(value, "/"); ok {
		value = strings.TrimSpace(before)
	}
	return parseIntSafe(value)
}

func parseMusicYear(value string) int {
	value = strings.TrimSpace(value)
	if len(value) < 4 {
		return 0
	}
	year := parseIntSafe(value[:4])
	if year < 1000 || year > 9999 {
		return 0
	}
	return year
}
