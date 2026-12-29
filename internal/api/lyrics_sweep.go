// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Fills missing track lyrics from the keyless LRCLIB catalog, one track at a time so a free service is never flooded

package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	lyricsFetchRunning atomic.Bool
	lyricsFetchWaiting atomic.Bool
	lyricsFetchDone    atomic.Int64
	lyricsFetchTotal   atomic.Int64
	lyricsFetchFound   atomic.Int64
)

// The catalog grows by contribution, so an unknown recording is worth asking about again, just not every night
const lyricsRetryWindow = 30 * 24 * time.Hour

const lyricsSourceFetched = "lrclib"

// First passes over a whole library take hours at the catalog's pace, and nothing is lost by stopping
var lyricsSweepBudget = 90 * time.Minute

// The catalog refuses often enough that a lower number spends most of a pass's budget on nothing
const lyricsBusyRetries = 6

// Non-refusal failures are not stamped, so without a limit a broken catalog is asked about every track every night
const lyricsFailureLimit = 5

type lyricsCandidate struct {
	fileID uuid.UUID
	query  metadata.LyricsQuery
}

// Manual runs retry inside the retry window and leave the schedule alone. Stored lyrics are never queried
func (s *Server) sweepTrackLyrics(manual bool) {
	if !manual && !settingsval.BoolDefault(s.currentJobsSettings().LyricsFetchEnabled, true) {
		return
	}
	if !lyricsFetchRunning.CompareAndSwap(false, true) {
		return
	}
	defer lyricsFetchRunning.Store(false)
	// Registered before any work, or a pass that spends its budget exporting is due again a minute later
	if !manual {
		defer s.writeJobStamp("lyrics_fetch")
	}
	defer s.notifySchedules()
	ctx, cancel := context.WithTimeout(s.bgCtx(), lyricsSweepBudget)
	defer cancel()
	s.syncStoredLyrics(ctx, nil)
	if ctx.Err() != nil {
		return
	}
	lyricsFetchDone.Store(0)
	lyricsFetchFound.Store(0)
	lyricsFetchTotal.Store(0)
	libraries, err := s.lyricsLibraries(ctx)
	if err != nil {
		s.sweepLogf("warn", "Could not load lyrics libraries: %v", err)
		return
	}
	retryBefore := time.Now().Add(-lyricsRetryWindow)
	if manual {
		retryBefore = time.Now()
	}
	checked, err := s.lyricsCandidates(ctx, libraries, retryBefore)
	if err != nil {
		s.sweepLogf("warn", "Could not load lyrics candidates: %v", err)
		return
	}
	lyricsFetchTotal.Store(int64(len(checked)))
	s.notifySchedules()
	defer s.notifySchedules()

	provider := metadata.NewLRCLibProvider(ctx)
	waits := 0
	failures := 0
	after := uuid.Nil
	for {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.sweepLogf("info", "Lyrics lookups reached their time limit after %d tracks, the rest follow on the next run", lyricsFetchDone.Load())
			}
			return
		}
		if !manual && !settingsval.BoolDefault(s.currentJobsSettings().LyricsFetchEnabled, true) {
			return
		}
		candidate, err := s.nextLyricsCandidate(ctx, libraries, after, retryBefore)
		if err != nil {
			s.sweepLogf("warn", "Could not load the next lyrics track: %v", err)
			return
		}
		if candidate == nil {
			return
		}
		if _, ok := checked[candidate.fileID]; !ok {
			checked[candidate.fileID] = false
			lyricsFetchTotal.Add(1)
		}
		result, err := provider.Lyrics(candidate.query)
		if errors.Is(err, metadata.ErrProviderBusy) {
			if waits++; waits > lyricsBusyRetries {
				s.sweepLogf("warn", "Lyrics lookups stop until the next run because the catalog keeps refusing requests: %v", err)
				return
			}
			if !s.waitOutBusyCatalog(ctx, err) {
				return
			}
			continue
		}
		waits = 0
		after = candidate.fileID
		if err != nil {
			s.logDebug("Lyrics lookup for %s remains pending: %v", candidate.query.Title, err)
			if failures++; failures >= lyricsFailureLimit {
				s.sweepLogf("warn", "Lyrics lookups stop until the next run after %d failed answers in a row: %v", failures, err)
				return
			}
		} else {
			failures = 0
			updated, err := s.storeTrackLyrics(*candidate, result)
			if err != nil {
				s.sweepLogf("warn", "Could not store lyrics for %s: %v", candidate.query.Title, err)
				return
			}
			for _, id := range updated {
				if done, eligible := checked[id]; eligible {
					if !done {
						checked[id] = true
						lyricsFetchDone.Add(1)
					}
					if result != nil && result.Text() != "" {
						lyricsFetchFound.Add(1)
					}
				}
			}
		}
		if !checked[candidate.fileID] {
			checked[candidate.fileID] = true
			lyricsFetchDone.Add(1)
		}
		s.notifySchedules()
	}
}

// One worker drains completed scans, coalescing repeat notifications without blocking the scanner
func (s *Server) queueTrackLyrics(libraryID uuid.UUID) {
	s.lyricsSyncMu.Lock()
	if s.lyricsSyncPending == nil {
		s.lyricsSyncPending = make(map[uuid.UUID]struct{})
	}
	s.lyricsSyncPending[libraryID] = struct{}{}
	if s.lyricsSyncRunning {
		s.lyricsSyncMu.Unlock()
		return
	}
	s.lyricsSyncRunning = true
	s.lyricsSyncMu.Unlock()
	if s.startBackground(func() {
		for {
			s.lyricsSyncMu.Lock()
			if len(s.lyricsSyncPending) == 0 || s.bgCtx().Err() != nil {
				s.lyricsSyncRunning = false
				clear(s.lyricsSyncPending)
				s.lyricsSyncMu.Unlock()
				return
			}
			var next uuid.UUID
			for id := range s.lyricsSyncPending {
				next = id
				break
			}
			delete(s.lyricsSyncPending, next)
			s.lyricsSyncMu.Unlock()
			s.fillNewTrackLyrics(next)
		}
	}) {
		return
	}
	s.lyricsSyncMu.Lock()
	s.lyricsSyncRunning = false
	clear(s.lyricsSyncPending)
	s.lyricsSyncMu.Unlock()
}

// Otherwise new tracks stay silent until the next nightly pass, a whole day after adding an album
func (s *Server) fillNewTrackLyrics(libraryID uuid.UUID) {
	ctx, cancel := context.WithTimeout(s.bgCtx(), lyricsSweepBudget)
	defer cancel()
	var music bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM libraries WHERE id = $1 AND library_type = 'music')`, libraryID).Scan(&music); err != nil || !music {
		return
	}
	var pending bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM media_files mf
			JOIN media m ON m.id = mf.media_id
			JOIN libraries l ON l.id = m.library_id
			WHERE m.library_id = $1 AND l.library_type = 'music' AND m.media_type = 'music'
			  AND COALESCE(mf.lyrics, '') = '' AND mf.lyrics_fetched_at IS NULL
			  AND mf.missing_since IS NULL AND m.missing_since IS NULL
			  AND COALESCE(mf.lyrics_source, '') <> 'instrumental'
		)`, libraryID).Scan(&pending)
	// The job exports every library before its lookups, so only a scan with nothing to look up exports here
	if err == nil && pending && settingsval.BoolDefault(s.currentJobsSettings().LyricsFetchEnabled, true) {
		s.startBackground(func() { s.sweepTrackLyrics(false) })
		return
	}
	s.syncStoredLyrics(ctx, &libraryID)
}

// Shows the job as paused while it waits, and reports false when the server shuts down first
func (s *Server) waitOutBusyCatalog(ctx context.Context, cause error) bool {
	pause := metadata.BusyPause(cause)
	s.sweepLogf("info", "Lyrics lookups wait %s, the catalog is refusing requests", pause.Round(time.Second))
	lyricsFetchWaiting.Store(true)
	s.notifySchedules()
	defer func() {
		lyricsFetchWaiting.Store(false)
		s.notifySchedules()
	}()
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// Tracks are only asked about while their library may look anything up online
const lyricsCandidateScope = `
	FROM media_files mf
	JOIN media m ON m.id = mf.media_id
	WHERE m.media_type = 'music'
	  AND COALESCE(mf.lyrics, '') = ''
	  AND COALESCE(mf.lyrics_source, '') <> 'instrumental'
	  AND mf.missing_since IS NULL AND m.missing_since IS NULL
	  AND COALESCE(mf.duration_seconds, 0) > 0
	  AND COALESCE(mf.title, '') <> ''
	  AND (mf.lyrics_fetched_at IS NULL OR mf.lyrics_fetched_at < $1)
	  AND mf.id > $2
	  AND m.library_id IN `

// Decided in Go because the two database engines read a JSON boolean differently
func (s *Server) lyricsLibraries(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, metadata_settings FROM libraries WHERE library_type = 'music'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var allowed []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var settings []byte
		if err := rows.Scan(&id, &settings); err != nil {
			return nil, err
		}
		if enabled, ok := settingsval.JSONMap(settings)["lookups_enabled"].(bool); ok && !enabled {
			continue
		}
		allowed = append(allowed, id)
	}
	return allowed, rows.Err()
}

func (s *Server) lyricsCandidates(ctx context.Context, libraries []uuid.UUID, retryBefore time.Time) (map[uuid.UUID]bool, error) {
	checked := make(map[uuid.UUID]bool)
	if len(libraries) == 0 {
		return checked, nil
	}
	args := database.Expand([]any{retryBefore, uuid.Nil}, libraries)
	rows, err := s.db.QueryContext(ctx, `SELECT mf.id`+lyricsCandidateScope+database.In(3, len(libraries)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		checked[id] = false
	}
	return checked, rows.Err()
}

// Read after each answer because sharing lyrics with another rip can resolve a later candidate
func (s *Server) nextLyricsCandidate(ctx context.Context, libraries []uuid.UUID, after uuid.UUID, retryBefore time.Time) (*lyricsCandidate, error) {
	if len(libraries) == 0 {
		return nil, nil
	}
	args := database.Expand([]any{retryBefore, after}, libraries)
	var candidate lyricsCandidate
	err := s.db.QueryRowContext(ctx, `
		SELECT mf.id, COALESCE(mf.title, ''), COALESCE(mf.artist, ''), COALESCE(m.album_artist, ''),
		       COALESCE(m.title, ''), COALESCE(mf.duration_seconds, 0), COALESCE(mf.isrc, '')`+
		lyricsCandidateScope+database.In(3, len(libraries))+
		` ORDER BY mf.id LIMIT 1`, args...).Scan(
		&candidate.fileID, &candidate.query.Title, &candidate.query.Artist, &candidate.query.AlbumArtist,
		&candidate.query.Album, &candidate.query.DurationSeconds, &candidate.query.ISRC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &candidate, nil
}

// Stamps every answer so a miss is not asked again tonight, and stores the words on every rip of the recording
func (s *Server) storeTrackLyrics(candidate lyricsCandidate, result *metadata.LyricsResult) ([]uuid.UUID, error) {
	text, source := "", ""
	if result != nil {
		text = result.Text()
		if result.Instrumental && text == "" {
			source = "instrumental"
		}
		if text != "" {
			source = lyricsSourceFetched
		}
	}
	text = metadata.NormalizeLyrics(text)
	scope := "id = $1"
	args := []any{candidate.fileID, text, source}
	if code := metadata.NormalizeISRC(candidate.query.ISRC); source != "" && code != "" {
		scope += " OR (isrc = $4 AND isrc <> '')"
		args = append(args, code)
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `
		UPDATE media_files
		SET lyrics = CASE WHEN $2 <> '' THEN $2 ELSE COALESCE(lyrics, '') END,
		    lyrics_source = CASE WHEN $3 <> '' THEN $3 ELSE lyrics_source END,
		    lyrics_fetched_at = NOW()
		WHERE COALESCE(lyrics, '') = '' AND COALESCE(lyrics_source, '') <> 'instrumental'
		  AND (`+scope+`)
		RETURNING id, file_path`, args...)
	if err != nil {
		return nil, err
	}
	var updated []uuid.UUID
	var paths []string
	for rows.Next() {
		var id uuid.UUID
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return nil, err
		}
		updated = append(updated, id)
		paths = append(paths, path)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if text != "" {
		for _, path := range paths {
			s.saveLyricsSidecar(path, text)
		}
	}
	return updated, nil
}

// Reuses saved recording answers and exports the database text without contacting a provider
func (s *Server) syncStoredLyrics(ctx context.Context, libraryID *uuid.UUID) {
	scope := ""
	var args []any
	if libraryID != nil {
		scope = " AND m.library_id = $1"
		args = append(args, *libraryID)
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_files AS target
		SET lyrics = known.lyrics, lyrics_source = known.lyrics_source, lyrics_fetched_at = known.lyrics_fetched_at
		FROM (
		 SELECT pending.id AS target_id, saved.lyrics, COALESCE(saved.lyrics_source, 'local') AS lyrics_source, saved.lyrics_fetched_at,
		        ROW_NUMBER() OVER (PARTITION BY pending.id ORDER BY CASE WHEN COALESCE(saved.lyrics, '') <> '' THEN 0 ELSE 1 END, saved.id) AS priority
		 FROM media_files pending
		 JOIN media m ON m.id = pending.media_id
		 JOIN media_files saved ON saved.isrc = pending.isrc AND saved.isrc <> ''
		 WHERE m.media_type = 'music' AND m.missing_since IS NULL
		   AND pending.missing_since IS NULL AND COALESCE(pending.lyrics, '') = ''
		   AND COALESCE(pending.lyrics_source, '') <> 'instrumental'
		   AND pending.isrc IS NOT NULL AND pending.isrc <> ''
		   AND (COALESCE(saved.lyrics, '') <> '' OR saved.lyrics_source = 'instrumental')`+scope+`
		) AS known
		WHERE known.priority = 1 AND target.id = known.target_id
		  AND COALESCE(target.lyrics, '') = '' AND COALESCE(target.lyrics_source, '') <> 'instrumental'`, args...)
	if err != nil {
		s.sweepLogf("warn", "Could not reuse stored lyrics: %v", err)
		return
	}
	type lyricExport struct {
		id         uuid.UUID
		path, text string
	}
	// Only words the catalog supplied exist nowhere else. A tag or a sidecar of the owner's already sits beside the track
	query := lyricsExportQuery
	args = append(args, uuid.Nil)
	if libraryID != nil {
		query = lyricsExportLibraryQuery
	}
	failures := 0
	for ctx.Err() == nil {
		if !s.lyricsSidecarsEnabled() {
			return
		}
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			s.sweepLogf("warn", "Could not load stored lyrics: %v", err)
			return
		}
		batch := make([]lyricExport, 0, lyricsExportBatch)
		err = scanRows(rows, func(rows *sql.Rows) error {
			var entry lyricExport
			if err := rows.Scan(&entry.id, &entry.path, &entry.text); err != nil {
				return err
			}
			batch = append(batch, entry)
			return nil
		})
		if err != nil {
			s.sweepLogf("warn", "Could not read stored lyrics: %v", err)
			return
		}
		for _, entry := range batch {
			if ctx.Err() != nil {
				return
			}
			args[len(args)-1] = entry.id
			if err := s.writeLyricsSidecar(entry.path, entry.text); err != nil {
				// An unmounted share fails every track the same way, and one line says so as well as thousands
				if failures++; failures >= lyricsFailureLimit {
					s.sweepLogf("warn", "Lyrics files are not written until the next run after %d failures in a row. %s", failures, err)
					return
				}
				continue
			}
			failures = 0
		}
		if len(batch) < lyricsExportBatch {
			return
		}
	}
}

const lyricsExportBatch = 64

const lyricsExportQuery = `
	SELECT mf.id, mf.file_path, mf.lyrics
	FROM media_files mf JOIN media m ON m.id = mf.media_id
	WHERE m.media_type = 'music' AND mf.lyrics_source = 'lrclib' AND COALESCE(mf.lyrics, '') <> ''
	  AND mf.missing_since IS NULL AND m.missing_since IS NULL
	  AND mf.id > $1 ORDER BY mf.id LIMIT 64`

const lyricsExportLibraryQuery = `
	SELECT mf.id, mf.file_path, mf.lyrics
	FROM media_files mf JOIN media m ON m.id = mf.media_id
	WHERE m.media_type = 'music' AND mf.lyrics_source = 'lrclib' AND COALESCE(mf.lyrics, '') <> ''
	  AND mf.missing_since IS NULL AND m.missing_since IS NULL AND m.library_id = $1
	  AND mf.id > $2 ORDER BY mf.id LIMIT 64`

func (s *Server) lyricsSidecarsEnabled() bool {
	settings := s.currentMetadataSettings()
	return settings.WriteNFO && settings.StoreMode == "local"
}

func (s *Server) writeLyricsSidecar(path, text string) error {
	full := mediapath.Resolve(s.config.MediaPath, path)
	if err := metadata.WriteLyricsSidecar(full, text); err != nil {
		return errors.New(fsdiag.WriteError("save lyrics", metadata.LyricsSidecarPath(full), err))
	}
	return nil
}

func (s *Server) saveLyricsSidecar(path, text string) {
	if !s.lyricsSidecarsEnabled() {
		return
	}
	if err := s.writeLyricsSidecar(path, text); err != nil {
		s.sweepLogf("warn", "%s", err)
	}
}

func lyricsFetchProgress() map[string]any {
	return map[string]any{
		"done":  lyricsFetchDone.Load(),
		"total": lyricsFetchTotal.Load(),
		"found": lyricsFetchFound.Load(),
	}
}

// An explicit per-track request may replace saved lyrics as well as retry missing ones
func (s *Server) refetchTrackLyrics(c *gin.Context) {
	fileID, err := uuid.Parse(c.Param("fileId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file id"})
		return
	}
	var query metadata.LyricsQuery
	err = s.db.QueryRow(`
		SELECT COALESCE(mf.title, ''), COALESCE(mf.artist, ''), COALESCE(m.album_artist, ''),
		       COALESCE(m.title, ''), COALESCE(mf.duration_seconds, 0), COALESCE(mf.isrc, '')
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE mf.id = $1 AND m.media_type IN `+mediatype.AudioSQL, fileID).
		Scan(&query.Title, &query.Artist, &query.AlbumArtist, &query.Album, &query.DurationSeconds, &query.ISRC)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Track not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	result, err := metadata.NewLRCLibProvider(c.Request.Context()).Lyrics(query)
	if errors.Is(err, metadata.ErrProviderBusy) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "The lyrics catalog is busy. Try again in a minute"})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Could not reach the lyrics catalog"})
		return
	}
	text := ""
	if result != nil {
		text = result.Text()
	}
	if err := s.replaceTrackLyrics(fileID, result); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not store the lyrics"})
		return
	}
	c.JSON(http.StatusOK, describeLyrics(text, lyricsSourceFetched))
}

// An admin asking again has decided the stored words are wrong, and an answer with no words clears them
func (s *Server) replaceTrackLyrics(fileID uuid.UUID, result *metadata.LyricsResult) error {
	text, source := "", ""
	if result != nil {
		text = result.Text()
		if result.Instrumental && text == "" {
			source = "instrumental"
		}
		if text != "" {
			source = lyricsSourceFetched
		}
	}
	text = metadata.NormalizeLyrics(text)
	var path string
	err := s.db.QueryRow(`
		UPDATE media_files
		SET lyrics = NULLIF($2, ''), lyrics_source = NULLIF($3, ''), lyrics_fetched_at = NOW()
		WHERE id = $1 RETURNING file_path
	`, fileID, text, source).Scan(&path)
	if err != nil {
		return err
	}
	s.saveLyricsSidecar(path, text)
	return nil
}
