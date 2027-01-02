// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scanner helpers that store ffprobe track data and remove media whose files are gone from disk

package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

var errUnreadableFile = errors.New("the file is damaged or incomplete")

// ffprobe says so of the content itself, where a busy or unreachable storage gives other errors that a later scan may not see again
var damagedFileSigns = []string{"Invalid data found when processing input", "moov atom not found"}

// Remembered with the size and time of the file, so a scan reads it again only once it changed
func (r *Scanner) rememberUnreadable(ctx context.Context, mediaFileID uuid.UUID, stat os.FileInfo, cause error) error {
	if !slices.ContainsFunc(damagedFileSigns, func(sign string) bool { return strings.Contains(cause.Error(), sign) }) {
		return cause
	}
	if _, err := r.deps.DB.ExecContext(ctx, `INSERT INTO media_file_probes (media_file_id, file_size, mtime, unreadable) VALUES ($1, $2, $3, TRUE)
		ON CONFLICT (media_file_id) DO UPDATE SET file_size = EXCLUDED.file_size, mtime = EXCLUDED.mtime, unreadable = TRUE`,
		mediaFileID, stat.Size(), stat.ModTime().Unix()); err != nil {
		return err
	}
	return fmt.Errorf("%w: %v", errUnreadableFile, cause)
}

// Markers and subtitle offsets were measured on the old content of a file that was overwritten under its own name
func forgetReplacedContent(ctx context.Context, tx *sql.Tx, mediaFileID uuid.UUID, size int64) error {
	var probed int64
	err := tx.QueryRowContext(ctx, `SELECT file_size FROM media_file_probes WHERE media_file_id = $1`, mediaFileID).Scan(&probed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && probed == size) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, query := range []string{
		`DELETE FROM media_segments WHERE media_file_id = $1`,
		`DELETE FROM subtitle_offsets WHERE media_file_id = $1`,
		`UPDATE media_files SET segments_analysed_at = NULL WHERE id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, query, mediaFileID); err != nil {
			return err
		}
	}
	return nil
}

func (r *Scanner) probeAndStoreTracks(ctx context.Context, mediaFileID uuid.UUID, absolutePath string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	before, err := os.Stat(absolutePath)
	if err != nil {
		return false, err
	}
	info, err := transcode.ProbeInBackground(ctx, transcode.FFprobeBin, absolutePath)
	if err != nil {
		r.deps.LogDebug("probe failed for %s: %v", absolutePath, err)
		return false, r.rememberUnreadable(ctx, mediaFileID, before, err)
	}

	var videoCodec, audioCodec sql.NullString
	var width, height, durationSeconds sql.NullInt32
	if v := info.PrimaryVideo(); v != nil {
		videoCodec = sql.NullString{String: v.CodecName, Valid: v.CodecName != ""}
		if v.Width > 0 {
			width = sql.NullInt32{Int32: int32(v.Width), Valid: true}
		}
		if v.Height > 0 {
			height = sql.NullInt32{Int32: int32(v.Height), Valid: true}
		}
	}
	audios := info.AudioStreams()
	if len(audios) > 0 && audios[0].CodecName != "" {
		audioCodec = sql.NullString{String: audios[0].CodecName, Valid: true}
	}
	if info.Duration > 0 {
		durationSeconds = sql.NullInt32{Int32: int32(info.Duration), Valid: true}
	}
	container := sql.NullString{String: info.FormatName, Valid: info.FormatName != ""}

	hasDefaultAudio := false
	for _, a := range audios {
		if a.Default {
			hasDefaultAudio = true
		}
	}
	var audioRows []audioTrackRow
	for i, a := range audios {
		channels := ""
		if a.ChannelLayout != "" {
			channels = a.ChannelLayout
		} else if a.Channels > 0 {
			channels = strconv.Itoa(a.Channels)
		}
		var bitrate sql.NullInt64
		if a.BitRate > 0 {
			bitrate = sql.NullInt64{Int64: int64(a.BitRate), Valid: true}
		}
		audioRows = append(audioRows, audioTrackRow{
			language: a.Language,
			codec:    a.CodecName,
			channels: channels,
			bitrate:  bitrate,
			def:      a.Default || (!hasDefaultAudio && i == 0),
			forced:   a.Forced,
			index:    a.Index,
		})
	}
	var subtitleRows []subtitleTrackRow
	maxIndex := -1
	for _, st := range info.SubtitleStreams() {
		subtitleRows = append(subtitleRows, subtitleTrackRow{
			language: st.Language,
			codec:    st.CodecName,
			def:      st.Default,
			forced:   st.Forced,
			index:    st.Index,
		})
		if st.Index > maxIndex {
			maxIndex = st.Index
		}
	}
	subtitleRows = append(subtitleRows, sidecarRowsFrom(transcode.DiscoverSidecarSubtitles(absolutePath), maxIndex+1)...)
	after, err := os.Stat(absolutePath)
	if err != nil {
		return true, err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return true, fmt.Errorf("file changed during probe")
	}
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return true, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := forgetReplacedContent(ctx, tx, mediaFileID, after.Size()); err != nil {
		return true, err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE media_files
		SET video_codec = $2,
		    audio_codec = $3,
		    width = $4,
		    height = $5,
		    container = $6,
		    duration_seconds = $7
		WHERE id = $1
	`, mediaFileID, videoCodec, audioCodec, width, height, container, durationSeconds)
	if err != nil {
		r.deps.LogDebug("probe: storing file details failed: %v", err)
		return true, err
	}

	if err := storeMediaTracks(tx, mediaFileID, audioRows, subtitleRows); err != nil {
		return true, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO media_file_probes (media_file_id, file_size, mtime) VALUES ($1, $2, $3)
        ON CONFLICT (media_file_id) DO UPDATE SET file_size = EXCLUDED.file_size, mtime = EXCLUDED.mtime, unreadable = FALSE`, mediaFileID, after.Size(), after.ModTime().Unix())
	if err != nil {
		return true, err
	}
	return true, tx.Commit()
}

func sidecarRowsFrom(sidecars []transcode.SubtitleRendition, startIndex int) []subtitleTrackRow {
	var out []subtitleTrackRow
	for i, sc := range sidecars {
		out = append(out, subtitleTrackRow{
			language:   sc.Language,
			codec:      sidecarSubtitleCodec(sc.Codec),
			forced:     sc.Forced,
			index:      startIndex + i,
			sourcePath: sc.SourcePath,
			title:      sc.Name,
		})
	}
	return out
}

func sidecarSubtitleCodec(ext string) string {
	switch strings.ToLower(ext) {
	case "srt":
		return "subrip"
	case "vtt":
		return "webvtt"
	case "ass", "ssa":
		return "ass"
	default:
		return strings.ToLower(ext)
	}
}

type audioTrackRow struct {
	language string
	codec    string
	channels string
	bitrate  sql.NullInt64
	def      bool
	forced   bool
	index    int
}

type subtitleTrackRow struct {
	language   string
	codec      string
	def        bool
	forced     bool
	index      int
	sourcePath string
	title      string
}

func (r *Scanner) replaceMediaTracks(mediaFileID uuid.UUID, audio []audioTrackRow, subtitles []subtitleTrackRow) bool {
	tx, err := r.deps.DB.Begin()
	if err != nil {
		r.deps.LogDebug("tracks: begin tx failed: %v", err)
		return false
	}
	defer func() { _ = tx.Rollback() }()

	if err := storeMediaTracks(tx, mediaFileID, audio, subtitles); err != nil {
		return false
	}
	return tx.Commit() == nil
}

func storeMediaTracks(tx *sql.Tx, mediaFileID uuid.UUID, audio []audioTrackRow, subtitles []subtitleTrackRow) error {
	if _, err := tx.Exec(`DELETE FROM media_audio_tracks WHERE media_file_id = $1`, mediaFileID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM media_subtitle_tracks WHERE media_file_id = $1`, mediaFileID); err != nil {
		return err
	}

	for _, a := range audio {
		_, err := tx.Exec(`
			INSERT INTO media_audio_tracks
				(media_file_id, track_index, language, codec, channels, bitrate, default_track, forced_track, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW())
		`,
			mediaFileID, a.index,
			database.NullIfBlank(a.language), database.NullIfBlank(a.codec), database.NullIfBlank(a.channels),
			a.bitrate, a.def, a.forced,
		)
		if err != nil {
			return err
		}
	}

	for _, st := range subtitles {
		if err := insertSubtitleTrack(tx, mediaFileID, st, st.index); err != nil {
			return err
		}
	}

	return nil
}

func (r *Scanner) cleanupMissingFiles(ctx context.Context, library *models.Library, logf jobLogger) error {
	standDown := r.shouldSkipMissingFileCleanup(library, logf)
	scope := scanScopeOf(ctx)
	rows, err := r.deps.DB.Query(`
		SELECT mf.id, mf.file_path, m.id, m.media_type, mf.missing_since
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE m.library_id = $1
	`, library.ID)
	if err != nil {
		logf.Warnf("Could not read files for cleanup: %v", err)
		return err
	}
	defer rows.Close()

	isVideoLibrary := !mediatype.IsAudioLibrary(library.LibraryType)
	roots := r.libraryRoots(library)
	singles := map[string]bool{}
	retentionDays := 0
	if r.deps.CurrentScannerSettings != nil {
		retentionDays = r.deps.CurrentScannerSettings().MissingRetentionDays
	}
	keptMissing := 0
	var orphans, missing []missingMediaFile
	var nowMissing, nowPresent []uuid.UUID
	for rows.Next() {
		var o missingMediaFile
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rows.Scan(&o.mediaFileID, &o.filePath, &o.mediaID, &o.mediaType, &o.missingSince); err != nil {
			logf.Warnf("Skipping a file row that could not be read during cleanup: %v", err)
			continue
		}
		if !scope.coversRel(o.filePath) {
			continue
		}
		abs := mediapath.Resolve(r.deps.Config.MediaPath, o.filePath)
		// Hidden like a file that is gone, so the history survives when the folder returns or another library takes it
		if len(roots) > 0 && !insideAny(roots, abs) {
			missing = append(missing, o)
			continue
		}
		if _, err := os.Stat(abs); err != nil {
			if os.IsNotExist(err) {
				missing = append(missing, o)
			} else {
				logf.Warnf("Keeping inaccessible file %s: %v", abs, err)
			}
			continue
		}
		if o.wasMissing() {
			nowPresent = append(nowPresent, o.mediaFileID)
		}
		if !mediatype.ShouldIndex(library.LibraryType, abs) || (isVideoLibrary && mediatype.InExtrasDir(o.filePath)) ||
			isTitleExtraPath(library.LibraryType, roots, abs, singles) {
			orphans = append(orphans, o)
			scanTallyOf(ctx).removed++
		}
	}
	if err := rows.Err(); err != nil {
		logf.Warnf("Could not read files for cleanup: %v", err)
		return err
	}
	if err := rows.Close(); err != nil {
		logf.Warnf("Could not close files for cleanup: %v", err)
		return err
	}
	// Showing what came back is safe while a root is down, only stamping and removing must wait for every root
	if standDown {
		if err := r.markFilesMissing(nil, nowPresent); err != nil {
			logf.Warnf("Could not record which files are back: %v", err)
			return err
		}
		if err := r.unmarkReturnedItems(library); err != nil {
			logf.Warnf("Could not record which items are back: %v", err)
			return err
		}
		return nil
	}
	for _, o := range missing {
		if retentionExpired(o, retentionDays) {
			orphans = append(orphans, o)
			continue
		}
		keptMissing++
		if !o.wasMissing() {
			nowMissing = append(nowMissing, o.mediaFileID)
		}
	}
	scanTallyOf(ctx).lost(nowMissing)

	if err := r.markFilesMissing(nowMissing, nowPresent); err != nil {
		logf.Warnf("Could not record which files are missing: %v", err)
		return err
	}
	if err := r.markItemsMissing(library); err != nil {
		logf.Warnf("Could not record which items are missing: %v", err)
		return err
	}
	if keptMissing > 0 && retentionDays > 0 {
		logf.Infof("%d files are missing, and the entries left without a file stay hidden for %d days", keptMissing, retentionDays)
	} else if keptMissing > 0 {
		logf.Infof("%d files are missing, and the entries left without a file stay hidden until someone removes them", keptMissing)
	}
	removedFiles, removedItems, removedAlbums, err := r.removeMissingFiles(library, orphans, retentionDays)
	if err != nil {
		logf.Warnf("Could not complete missing-file cleanup: %v", err)
		return err
	}
	if removedFiles > 0 {
		logf.Infof("Removed %d files that no longer exist and %d items left without any file", removedFiles, removedItems)
	}
	if removedAlbums > 0 {
		logf.Infof("Removed %d empty audio albums", removedAlbums)
	}
	return nil
}

type missingMediaFile struct {
	mediaFileID  uuid.UUID
	mediaID      uuid.UUID
	mediaType    string
	filePath     string
	missingSince sql.NullTime
}

func (o missingMediaFile) wasMissing() bool {
	return o.missingSince.Valid
}

func (r *Scanner) removeMissingFiles(library *models.Library, orphans []missingMediaFile, retentionDays int) (int64, int64, int64, error) {
	if len(orphans) == 0 && !mediatype.IsAudioLibrary(library.LibraryType) && retentionDays <= 0 {
		return 0, 0, 0, nil
	}
	tx, err := r.deps.DB.Begin()
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var removedFiles, removedItems, removedAlbums int64
	touchedSeries := map[uuid.UUID]struct{}{}
	for _, o := range orphans {
		if mediatype.IsSeries(o.mediaType) {
			if _, err := tx.Exec(`DELETE FROM tv_episodes WHERE media_file_id = $1`, o.mediaFileID); err != nil {
				return 0, 0, 0, err
			}
			touchedSeries[o.mediaID] = struct{}{}
		}
		if mediatype.IsAlbum(o.mediaType) {
			if err := ghostPlaylistEntries(tx, o); err != nil {
				return 0, 0, 0, err
			}
		}
		// Deleting the file below drops its entry from every playlist that held it
		if _, err := tx.Exec(`UPDATE playlists SET updated_at = NOW()
			WHERE id IN (SELECT playlist_id FROM playlist_tracks WHERE media_file_id = $1)`, o.mediaFileID); err != nil {
			return 0, 0, 0, err
		}
		result, err := tx.Exec(`DELETE FROM media_files WHERE id = $1`, o.mediaFileID)
		if err != nil {
			return 0, 0, 0, err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return 0, 0, 0, err
		}
		removedFiles += removed
		if mediatype.IsSeries(o.mediaType) {
			continue
		}
		result, err = tx.Exec(`DELETE FROM media WHERE id = $1 AND NOT EXISTS (SELECT 1 FROM media_files WHERE media_id = media.id)`, o.mediaID)
		if err != nil {
			return 0, 0, 0, err
		}
		removed, err = result.RowsAffected()
		if err != nil {
			return 0, 0, 0, err
		}
		removedItems += removed
	}
	for mediaID := range touchedSeries {
		removed, err := pruneEmptySeries(tx, mediaID)
		if err != nil {
			return 0, 0, 0, err
		}
		removedItems += removed
	}
	if mediatype.IsAudioLibrary(library.LibraryType) {
		result, err := tx.Exec(`
			DELETE FROM media
			WHERE library_id = $1
			  AND media_type IN `+mediatype.AudioSQL+`
			  AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id)
		`, library.ID)
		if err != nil {
			return 0, 0, 0, err
		}
		removedAlbums, err = result.RowsAffected()
		if err != nil {
			return 0, 0, 0, err
		}
	} else if retentionDays > 0 {
		// An entry can outlive its file rows, and no orphan file will ever come along to carry it out
		result, err := tx.Exec(`
			DELETE FROM media
			WHERE library_id = $1
			  AND missing_since IS NOT NULL
			  AND missing_since < $2
			  AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id)
		`, library.ID, time.Now().Add(-time.Duration(retentionDays)*24*time.Hour))
		if err != nil {
			return 0, 0, 0, err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return 0, 0, 0, err
		}
		removedItems += removed
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	return removedFiles, removedItems, removedAlbums, nil
}

// Ghost tracks keep their place so a later scan can match them again, and entries added by hand become ghosts without a source
func ghostPlaylistEntries(tx *sql.Tx, o missingMediaFile) error {
	fallbackTitle := strings.TrimSuffix(filepath.Base(o.filePath), filepath.Ext(o.filePath))
	_, err := tx.Exec(`
		INSERT INTO playlist_ghost_tracks (playlist_id, position, title, artist, album, source, external_id, duration_seconds, isrc)
		SELECT pt.playlist_id, pt.position, COALESCE(NULLIF(mf.title, ''), $2),
		       COALESCE(NULLIF(mf.artist, ''), m.album_artist, ''), m.title,
		       COALESCE(pt.source, ''), COALESCE(pt.external_id, ''), mf.duration_seconds, mf.isrc
		FROM playlist_tracks pt
		JOIN media_files mf ON mf.id = pt.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE pt.media_file_id = $1
		ON CONFLICT (playlist_id, source, external_id) WHERE source != '' AND external_id != ''
		DO UPDATE SET position = EXCLUDED.position, title = EXCLUDED.title, artist = EXCLUDED.artist,
		              album = EXCLUDED.album, duration_seconds = EXCLUDED.duration_seconds, isrc = EXCLUDED.isrc
	`, o.mediaFileID, fallbackTitle)
	return err
}

// Picks up a dropped or removed .srt without a re-probe
func (r *Scanner) reconcileSidecarSubtitles(ctx context.Context, library *models.Library) {
	if mediatype.IsAudioLibrary(library.LibraryType) {
		return
	}

	type fileRef struct {
		id   uuid.UUID
		path string
	}
	var files []fileRef
	rows, err := r.deps.DB.Query(`
		SELECT mf.id, mf.file_path
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE m.library_id = $1
	`, library.ID)
	if err != nil {
		return
	}
	for rows.Next() {
		var f fileRef
		if err := rows.Scan(&f.id, &f.path); err != nil {
			r.deps.LogDebug("probe: skipped a row that failed to scan: %v", err)
			continue
		}
		files = append(files, f)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return
	}

	existing := map[uuid.UUID][]string{}
	extRows, err := r.deps.DB.Query(`
		SELECT mst.media_file_id, mst.source_path
		FROM media_subtitle_tracks mst
		JOIN media_files mf ON mst.media_file_id = mf.id
		JOIN media m ON mf.media_id = m.id
		WHERE m.library_id = $1 AND mst.source_path IS NOT NULL
		ORDER BY mst.source_path
	`, library.ID)
	if err != nil {
		return
	}
	for extRows.Next() {
		var id uuid.UUID
		var path string
		if err := extRows.Scan(&id, &path); err == nil {
			existing[id] = append(existing[id], path)
		}
	}
	rowsErr = extRows.Err()
	extRows.Close()
	if rowsErr != nil {
		return
	}

	// Every video in a folder shares one listing, and a folder without a subtitle file only matters while stored rows remain to clear
	type listing struct {
		names        []string
		hasSubtitles bool
		unavailable  bool
	}
	listings := map[string]listing{}
	listDir := func(dir string) listing {
		if l, ok := listings[dir]; ok {
			return l
		}
		var l listing
		if entries, err := os.ReadDir(dir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				l.names = append(l.names, entry.Name())
				l.hasSubtitles = l.hasSubtitles || mediatype.IsSubtitleFile(entry.Name())
			}
		} else {
			l.unavailable = true
			r.deps.LogDebug("subtitles: keeping tracks in unavailable folder %s: %v", dir, err)
		}
		listings[dir] = l
		return l
	}

	scope := scanScopeOf(ctx)
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		if !scope.coversRel(f.path) {
			continue
		}
		abs := mediapath.Resolve(r.deps.Config.MediaPath, f.path)
		dir := listDir(filepath.Dir(abs))
		if dir.unavailable {
			continue
		}
		if !dir.hasSubtitles && len(existing[f.id]) == 0 {
			continue
		}
		discovered := sidecarRowsFrom(transcode.SidecarSubtitlesAmong(abs, dir.names), 0)
		found := make([]string, 0, len(discovered))
		for _, d := range discovered {
			found = append(found, d.sourcePath)
		}
		sort.Strings(found)
		if slices.Equal(found, existing[f.id]) {
			continue
		}
		r.replaceExternalSubtitleRows(f.id, discovered)
	}
}

func (r *Scanner) replaceExternalSubtitleRows(mediaFileID uuid.UUID, external []subtitleTrackRow) {
	var base int
	if err := r.deps.DB.QueryRow(`
		SELECT COALESCE(MAX(track_index), -1) + 1
		FROM media_subtitle_tracks
		WHERE media_file_id = $1 AND source_path IS NULL
	`, mediaFileID).Scan(&base); err != nil {
		r.deps.LogDebug("subtitles: reading embedded indices failed: %v", err)
		return
	}

	tx, err := r.deps.DB.Begin()
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM media_subtitle_tracks WHERE media_file_id = $1 AND source_path IS NOT NULL`, mediaFileID); err != nil {
		return
	}
	for i, st := range external {
		if err := insertSubtitleTrack(tx, mediaFileID, st, base+i); err != nil {
			r.deps.LogDebug("subtitles: insert failed: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		r.deps.LogDebug("subtitles: commit failed: %v", err)
	}
}

func insertSubtitleTrack(tx *sql.Tx, mediaFileID uuid.UUID, st subtitleTrackRow, trackIndex int) error {
	_, err := tx.Exec(`
		INSERT INTO media_subtitle_tracks
			(media_file_id, track_index, language, codec, default_track, forced_track, source_path, title, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NOW())
	`,
		mediaFileID, trackIndex,
		database.NullIfBlank(st.language), database.NullIfBlank(st.codec),
		st.def, st.forced,
		database.NullIfBlank(st.sourcePath), database.NullIfBlank(st.title),
	)
	return err
}

// Missing roots block cleanup even when automatic removal is enabled
func (r *Scanner) shouldSkipMissingFileCleanup(library *models.Library, logf jobLogger) bool {
	for _, libraryPath := range library.Paths {
		resolved := mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			logf.Warnf("Library root is unavailable, missing files are neither marked nor removed: %s", resolved)
			return true
		}
		// Mountpoints without their storage are empty directories, which no library that holds files ever is
		if entries, err := os.ReadDir(resolved); err == nil && len(entries) == 0 {
			logf.Warnf("Library root is empty, missing files are neither marked nor removed: %s", resolved)
			return true
		}
	}
	return false
}

// Files found missing in this scan are stamped first and removed by a later one, and zero days keeps them until an admin removes the entry
func retentionExpired(o missingMediaFile, retentionDays int) bool {
	if retentionDays <= 0 || !o.missingSince.Valid {
		return false
	}
	return time.Since(o.missingSince.Time) > time.Duration(retentionDays)*24*time.Hour
}

const mediaHasPresentFile = `EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = media.id AND mf.missing_since IS NULL)`

// Entries whose file rows are already deleted count as missing too, or they would sit in every listing with nothing to play
func (r *Scanner) markItemsMissing(library *models.Library) error {
	if _, err := r.deps.DB.Exec(`UPDATE media SET missing_since = NOW() WHERE library_id = $1 AND missing_since IS NULL AND NOT `+mediaHasPresentFile, library.ID); err != nil {
		return err
	}
	return r.unmarkReturnedItems(library)
}

func (r *Scanner) unmarkReturnedItems(library *models.Library) error {
	_, err := r.deps.DB.Exec(`UPDATE media SET missing_since = NULL WHERE library_id = $1 AND missing_since IS NOT NULL AND `+mediaHasPresentFile, library.ID)
	return err
}

// The stamp lets a client say why an entry does not play
func (r *Scanner) markFilesMissing(missing, present []uuid.UUID) error {
	for _, batch := range []struct {
		ids   []uuid.UUID
		query string
	}{
		{missing, `UPDATE media_files SET missing_since = NOW() WHERE id IN `},
		{present, `UPDATE media_files SET missing_since = NULL WHERE id IN `},
	} {
		if len(batch.ids) == 0 {
			continue
		}
		if _, err := r.deps.DB.Exec(batch.query+database.In(1, len(batch.ids)), database.Expand(nil, batch.ids)...); err != nil {
			return err
		}
	}
	return nil
}
