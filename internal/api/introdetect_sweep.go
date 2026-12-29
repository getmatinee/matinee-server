// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Intro and outro detection over every unanalyzed season, stored window by window on an INTRODETECT_WORKERS pool

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/introdetect"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	introDetectRunning        atomic.Bool
	introDetectSeasonsDone    atomic.Int64
	introDetectSeasonsTotal   atomic.Int64
	introDetectEpisodesDone   atomic.Int64
	introDetectEpisodesTotal  atomic.Int64
	introDetectEpisodesMarked atomic.Int64

	introDetectBusyMu  sync.Mutex
	introDetectBusy    = map[uuid.UUID]bool{}
	introDetectCurrent = map[uuid.UUID]string{}
)

// Shared by the sweep and manual re-runs
func (s *Server) introDetectSlot() chan struct{} {
	s.introSlotsOnce.Do(func() {
		workers := max(s.config.IntroDetectWorkers, 1)
		s.introSlots = make(chan struct{}, workers)
	})
	return s.introSlots
}

// Longer seasons run as consecutive windows of this size, each stored and stamped on its own
const introDetectWindowEpisodes = 100

// The fingerprint pass is quadratic in the window size, so the window cap keeps a season inside this deadline
const introDetectWindowTimeout = 30 * time.Minute

// The sweep and manual re-runs both claim here, so a season is never analyzed twice at once
func introDetectTryAcquire(seasonID uuid.UUID) bool {
	introDetectBusyMu.Lock()
	defer introDetectBusyMu.Unlock()
	if introDetectBusy[seasonID] {
		return false
	}
	introDetectBusy[seasonID] = true
	return true
}

func introDetectRelease(seasonID uuid.UUID) {
	introDetectBusyMu.Lock()
	defer introDetectBusyMu.Unlock()
	delete(introDetectBusy, seasonID)
}

func introDetectIsBusy(seasonID uuid.UUID) bool {
	introDetectBusyMu.Lock()
	defer introDetectBusyMu.Unlock()
	return introDetectBusy[seasonID]
}

// Empty label clears it
func introDetectSetCurrent(seasonID uuid.UUID, label string) {
	introDetectBusyMu.Lock()
	defer introDetectBusyMu.Unlock()
	if label == "" {
		delete(introDetectCurrent, seasonID)
		return
	}
	introDetectCurrent[seasonID] = label
}

func introDetectCurrentItem() string {
	introDetectBusyMu.Lock()
	defer introDetectBusyMu.Unlock()
	labels := make([]string, 0, len(introDetectCurrent))
	for _, label := range introDetectCurrent {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	return strings.Join(labels, ", ")
}

type pendingSeason struct {
	id     uuid.UUID
	number int
	series string
	files  int
}

func (s *Server) pendingIntroSeasons() ([]pendingSeason, error) {
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT ts.id, ts.season_number, m.title, COUNT(DISTINCT te.media_file_id)
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		JOIN media m ON tv.media_id = m.id
		JOIN libraries l ON l.id = m.library_id
		JOIN tv_episodes te ON te.season_id = ts.id
		JOIN media_files mf ON mf.id = te.media_file_id
		WHERE te.media_file_id IS NOT NULL AND l.plugin_id IS NULL
		GROUP BY ts.id, ts.season_number, m.title
		HAVING COUNT(te.media_file_id) >= 1
		   AND COUNT(te.media_file_id) FILTER (WHERE mf.segments_analysed_at IS NULL) > 0
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seasons []pendingSeason
	for rows.Next() {
		var p pendingSeason
		if err := rows.Scan(&p.id, &p.number, &p.series, &p.files); err != nil {
			s.logDebug("intro detect: skipped a row that failed to scan: %v", err)
			continue
		}
		seasons = append(seasons, p)
	}
	return seasons, rows.Err()
}

// Manual runs ignore the enabled setting
func (s *Server) sweepIntroDetect(manual bool) {
	if !introDetectRunning.CompareAndSwap(false, true) {
		return
	}
	s.notifySchedules()
	defer introDetectRunning.Store(false)
	defer s.writeJobStamp("intro_detect")

	seasons, err := s.pendingIntroSeasons()
	if err != nil {
		s.sweepLogf("warn", "Intro detection: season query failed: %v", err)
		return
	}

	episodes := 0
	for _, season := range seasons {
		episodes += season.files
	}
	introDetectSeasonsTotal.Store(int64(len(seasons)))
	introDetectSeasonsDone.Store(0)
	introDetectEpisodesTotal.Store(int64(episodes))
	introDetectEpisodesDone.Store(0)
	introDetectEpisodesMarked.Store(0)
	s.notifySchedules()

	if len(seasons) == 0 {
		s.logDebug("Intro detection: nothing to do, all seasons analyzed")
		return
	}
	s.sweepLogf("info", "Intro detection: %d seasons with %d episodes queued", len(seasons), episodes)

	var analyzed atomic.Int64
	var stopped atomic.Bool
	queue := make(chan pendingSeason)
	slots := s.introDetectSlot()
	var wg sync.WaitGroup
	for i := 0; i < s.config.IntroDetectWorkers; i++ {
		wg.Go(func() {
			for season := range queue {
				if stopped.Load() || s.bgCtx().Err() != nil {
					continue
				}
				if !manual && !settingsval.BoolDefault(s.currentJobsSettings().IntroDetectEnabled, true) {
					stopped.Store(true)
					continue
				}
				// Seasons a manual re-run holds are already producing their markers
				if introDetectTryAcquire(season.id) {
					// Waiting for a worker must still answer a shutdown
					select {
					case slots <- struct{}{}:
					case <-s.bgCtx().Done():
						introDetectRelease(season.id)
						continue
					}
					label := fmt.Sprintf("%s season %d", season.series, season.number)
					if marked, err := s.detectSeasonIntros(season.id, label); err == nil && marked >= 0 {
						analyzed.Add(1)
					}
					<-slots
					introDetectRelease(season.id)
				} else {
					introDetectEpisodesDone.Add(int64(season.files))
				}
				introDetectSeasonsDone.Add(1)
				s.notifySchedules()
			}
		})
	}
	for _, season := range seasons {
		queue <- season
	}
	close(queue)
	wg.Wait()
	if s.bgCtx().Err() != nil {
		s.sweepLogf("info", "Intro detection: server shutting down, %d seasons analyzed", analyzed.Load())
		return
	}
	if stopped.Load() {
		s.sweepLogf("info", "Intro detection: disabled mid-sweep, stopping (%d seasons analyzed)", analyzed.Load())
		return
	}
	s.sweepLogf("info", "Intro detection finished: %d seasons analyzed, %d episodes marked", analyzed.Load(), introDetectEpisodesMarked.Load())
}

func (s *Server) detectSeasonIntros(seasonID uuid.UUID, label string) (int, error) {
	eps, analysed, missing, err := s.loadSeasonEpisodesForDetect(seasonID)
	if err != nil {
		return 0, err
	}
	if len(missing) > 0 {
		// Unreachable files back off like failed ones, which keeps the season out of the next sweep without stamping them
		s.sweepLogf("info", "Intro detection: %s has %d unreachable files, analysing the rest", label, len(missing))
		s.backOffMissingEpisodes(missing)
		introDetectEpisodesDone.Add(int64(len(missing)))
	}
	if len(eps) == 0 {
		return 0, nil
	}

	cfg := introdetect.DefaultConfig()
	cfg.FFmpegBin = transcode.FFmpegBin
	cfg.FFprobeBin = transcode.FFprobeBin
	cfg.Logf = s.logDebug
	analyze := func(ctx context.Context, window []introdetect.Episode) ([]introdetect.Result, error) {
		return introdetect.AnalyzeSeason(ctx, cfg, window)
	}
	windows := partitionEpisodes(eps, introDetectWindowEpisodes)
	return s.analyseSeasonWindows(seasonID, label, windows, analysed, analyze)
}

func partitionEpisodes(eps []introdetect.Episode, size int) [][]introdetect.Episode {
	var windows [][]introdetect.Episode
	for start := 0; start < len(eps); start += size {
		windows = append(windows, eps[start:min(start+size, len(eps))])
	}
	return windows
}

func windowAnalysed(window []introdetect.Episode, analysed map[uuid.UUID]bool) bool {
	for _, ep := range window {
		if !analysed[ep.MediaFileID] {
			return false
		}
	}
	return true
}

type windowAnalyzer func(ctx context.Context, window []introdetect.Episode) ([]introdetect.Result, error)

// Each window is stored as it completes, so a timeout costs one window and not the season
func (s *Server) analyseSeasonWindows(seasonID uuid.UUID, label string, windows [][]introdetect.Episode, analysed map[uuid.UUID]bool, analyze windowAnalyzer) (int, error) {
	defer introDetectSetCurrent(seasonID, "")
	var total windowCounts
	var failures []error
	episodes := 0
	for w, window := range windows {
		item := label
		if len(windows) > 1 {
			item = fmt.Sprintf("%s, window %d/%d", label, w+1, len(windows))
		}
		introDetectSetCurrent(seasonID, item)
		s.notifySchedules()
		if windowAnalysed(window, analysed) {
			introDetectEpisodesDone.Add(int64(len(window)))
			continue
		}

		ctx, cancel := context.WithTimeout(s.bgCtx(), introDetectWindowTimeout)
		results, analyzeErr := analyze(ctx, window)
		cancel()

		counts, storeErr := s.storeWindowResults(results, analyzeErr == nil)
		if storeErr != nil {
			s.sweepLogf("warn", "Intro detection: could not store %s window %d/%d: %v", label, w+1, len(windows), storeErr)
			return total.marked, storeErr
		}
		for _, result := range results {
			if result.Skipped != "" {
				s.sweepLogf("info", "Intro detection: skipped audio analysis for %s: %s", result.MediaFileID, result.Skipped)
			}
		}
		total.marked += counts.marked
		total.intros += counts.intros
		total.outros += counts.outros
		total.recaps += counts.recaps
		episodes += len(window)
		introDetectEpisodesDone.Add(int64(len(window)))
		if analyzeErr != nil {
			s.sweepLogf("warn", "Intro detection: %s stopped in window %d/%d, will resume next sweep: %v", label, w+1, len(windows), analyzeErr)
			if errors.Is(analyzeErr, context.Canceled) || errors.Is(analyzeErr, context.DeadlineExceeded) || errors.Is(analyzeErr, ffmpegrun.ErrBusy) {
				return total.marked, analyzeErr
			}
			failures = append(failures, analyzeErr)
		}
	}
	s.sweepLogf("info", "Intro detection: %s analyzed, %d episodes: %d intros, %d outros, %d recaps found", label, episodes, total.intros, total.outros, total.recaps)
	return total.marked, errors.Join(failures...)
}

type windowCounts struct {
	marked, recaps, intros, outros int
}

// Replaces markers and stamps successful files atomically while keeping failed files retryable
func (s *Server) storeWindowResults(results []introdetect.Result, complete bool) (windowCounts, error) {
	var counts windowCounts
	tx, err := s.db.BeginTx(s.bgCtx(), nil)
	if err != nil {
		return counts, err
	}
	defer func() { _ = tx.Rollback() }()
	var ids []uuid.UUID
	for _, result := range results {
		if complete || result.Complete {
			ids = append(ids, result.MediaFileID)
		}
	}
	if len(ids) > 0 {
		if _, err := tx.Exec(`DELETE FROM media_segments WHERE segment_type IN ('recap', 'intro', 'outro') AND media_file_id IN `+database.In(1, len(ids)), database.Expand([]any{}, ids)...); err != nil {
			return counts, err
		}
	}
	for _, r := range results {
		if r.Failure != "" {
			if err := s.recordAnalysisFailure(tx, r.MediaFileID, r.Failure); err != nil {
				return counts, err
			}
		} else if complete || r.Complete {
			if _, err := tx.Exec(`DELETE FROM intro_analysis_failures WHERE media_file_id = $1`, r.MediaFileID); err != nil {
				return counts, err
			}
		}
		for _, segment := range []struct {
			kind  string
			value *introdetect.Segment
			count *int
		}{
			{"intro", r.Intro, &counts.intros}, {"outro", r.Outro, &counts.outros}, {"recap", r.Recap, &counts.recaps},
		} {
			if segment.value == nil {
				continue
			}
			if err := s.storeSegment(tx, r.MediaFileID, segment.kind, segment.value); err != nil {
				return windowCounts{}, err
			}
			(*segment.count)++
		}
		if complete || r.Complete {
			if err := s.stampAnalysed(tx, r.MediaFileID); err != nil {
				return windowCounts{}, err
			}
		}
		if r.Intro != nil || r.Outro != nil {
			counts.marked++
		}
	}
	if err := tx.Commit(); err != nil {
		return windowCounts{}, err
	}
	introDetectEpisodesMarked.Add(int64(counts.marked))
	return counts, nil
}

const introAnalysisBackoff = 6 * time.Hour

// The recorded size and mtime make a replaced file retryable before the window is over
func (s *Server) recordAnalysisFailure(db execer, fileID uuid.UUID, message string) error {
	_, err := db.ExecContext(s.bgCtx(), `INSERT INTO intro_analysis_failures (media_file_id, file_size, mtime, retry_after, error)
        SELECT id, COALESCE(file_size, 0), COALESCE(mtime, 0), $2, $3 FROM media_files WHERE id = $1
        ON CONFLICT (media_file_id) DO UPDATE SET file_size = EXCLUDED.file_size, mtime = EXCLUDED.mtime, retry_after = EXCLUDED.retry_after, error = EXCLUDED.error`,
		fileID, time.Now().UTC().Add(introAnalysisBackoff), message)
	return err
}

// One row per file, so an offline mount costs those episodes and not the season around them
func (s *Server) backOffMissingEpisodes(fileIDs []uuid.UUID) {
	for _, fileID := range fileIDs {
		if err := s.recordAnalysisFailure(s.db, fileID, "Could not read the file on disk"); err != nil {
			s.sweepLogf("warn", "Intro detection: could not record the unreachable file %s: %v", fileID, err)
		}
	}
}

func (s *Server) loadSeasonEpisodesForDetect(seasonID uuid.UUID) (eps []introdetect.Episode, analysed map[uuid.UUID]bool, missing []uuid.UUID, err error) {
	analysed = map[uuid.UUID]bool{}
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT te.media_file_id, mf.file_path, COALESCE(mf.duration_seconds, 0), mf.segments_analysed_at IS NOT NULL
		FROM tv_episodes te
		JOIN media_files mf ON mf.id = te.media_file_id
		WHERE te.season_id = $1 AND NOT EXISTS (
            SELECT 1 FROM intro_analysis_failures f WHERE f.media_file_id = mf.id AND f.retry_after > NOW()
                AND f.file_size = COALESCE(mf.file_size, 0) AND f.mtime = COALESCE(mf.mtime, 0))
        ORDER BY te.episode_number
	`, seasonID)
	if err != nil {
		return nil, analysed, nil, err
	}
	defer rows.Close()

	seen := map[uuid.UUID]bool{}
	for rows.Next() {
		var fileID uuid.UUID
		var filePath string
		var duration int
		var stamped bool
		if err := rows.Scan(&fileID, &filePath, &duration, &stamped); err != nil {
			return nil, analysed, missing, err
		}
		// Multi-episode files share one media_files row. Analyze it once
		if seen[fileID] {
			continue
		}
		seen[fileID] = true
		fullPath := mediapath.Resolve(s.config.MediaPath, filePath)
		if _, err := os.Stat(fullPath); err != nil {
			missing = append(missing, fileID)
			continue
		}
		if stamped {
			analysed[fileID] = true
		}
		eps = append(eps, introdetect.Episode{
			MediaFileID: fileID,
			Path:        fullPath,
			Duration:    float64(duration),
		})
	}
	return eps, analysed, missing, rows.Err()
}

// Analysis that found nothing writes no row, the analysed stamp records that it ran
func (s *Server) storeSegment(db execer, fileID uuid.UUID, segmentType string, seg *introdetect.Segment) error {
	_, err := db.ExecContext(s.bgCtx(), `
		INSERT INTO media_segments (media_file_id, segment_type, start_seconds, end_seconds, source)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (media_file_id, segment_type)
		DO UPDATE SET start_seconds = EXCLUDED.start_seconds,
		              end_seconds = EXCLUDED.end_seconds,
		              source = EXCLUDED.source
	`, fileID, segmentType, seg.Start, seg.End, seg.Source)
	return err
}

func (s *Server) stampAnalysed(db execer, fileID uuid.UUID) error {
	_, err := db.ExecContext(s.bgCtx(), `UPDATE media_files SET segments_analysed_at = NOW() WHERE id = $1`, fileID)
	return err
}

func (s *Server) getAdminIntroStatus(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT ts.id, ts.season_number,
		       COUNT(DISTINCT te.media_file_id) AS files,
		       COUNT(DISTINCT te.media_file_id) FILTER (WHERE mf.segments_analysed_at IS NOT NULL) AS marked,
		       COUNT(DISTINCT te.media_file_id) FILTER (WHERE si.media_file_id IS NOT NULL) AS intros,
		       COUNT(DISTINCT te.media_file_id) FILTER (WHERE so.media_file_id IS NOT NULL) AS outros
		FROM tv_series tv
		JOIN media m ON m.id = tv.media_id
		JOIN tv_seasons ts ON ts.series_id = tv.id
		JOIN tv_episodes te ON te.season_id = ts.id AND te.media_file_id IS NOT NULL
		JOIN media_files mf ON mf.id = te.media_file_id
		LEFT JOIN media_segments si ON si.media_file_id = te.media_file_id AND si.segment_type = 'intro'
		LEFT JOIN media_segments so ON so.media_file_id = te.media_file_id AND so.segment_type = 'outro'
		WHERE tv.media_id = $1 AND NOT `+inPluginLibrarySQL+`
		GROUP BY ts.id, ts.season_number
		ORDER BY ts.season_number
	`, mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load intro status"})
		return
	}
	defer rows.Close()

	type analysisFailure struct {
		MediaFileID uuid.UUID `json:"media_file_id"`
		FilePath    string    `json:"file_path"`
		Error       string    `json:"error"`
		RetryAfter  time.Time `json:"retry_after"`
	}
	type seasonStatus struct {
		SeasonNumber int               `json:"season_number"`
		Episodes     int               `json:"episodes"`
		Marked       int               `json:"marked"`
		IntrosFound  int               `json:"intros_found"`
		OutrosFound  int               `json:"outros_found"`
		Status       string            `json:"status"`
		Detecting    bool              `json:"detecting"`
		Failures     []analysisFailure `json:"failures"`
	}
	seasons := []seasonStatus{}
	for rows.Next() {
		var seasonID uuid.UUID
		var st seasonStatus
		if err := rows.Scan(&seasonID, &st.SeasonNumber, &st.Episodes, &st.Marked, &st.IntrosFound, &st.OutrosFound); err != nil {
			s.logDebug("intro detect: skipped a row that failed to scan: %v", err)
			continue
		}
		st.Detecting = introDetectIsBusy(seasonID)
		st.Failures = []analysisFailure{}
		switch {
		case st.Episodes > 0 && st.Marked == st.Episodes:
			st.Status = "done"
		case st.Marked == 0:
			st.Status = "pending"
		default:
			st.Status = "partial"
		}
		seasons = append(seasons, st)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load intro status"})
		return
	}
	rows.Close()
	failures, err := s.db.QueryContext(c.Request.Context(), `
 SELECT DISTINCT ts.season_number, mf.id, mf.file_path, f.error, f.retry_after
 FROM intro_analysis_failures f JOIN media_files mf ON mf.id = f.media_file_id
 JOIN tv_episodes te ON te.media_file_id = mf.id JOIN tv_seasons ts ON ts.id = te.season_id
 WHERE mf.media_id = $1 AND f.file_size = COALESCE(mf.file_size, 0) AND f.mtime = COALESCE(mf.mtime, 0)
 ORDER BY ts.season_number, mf.file_path`, mediaID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load intro failures"})
		return
	}
	defer failures.Close()
	for failures.Next() {
		var season int
		var failure analysisFailure
		if err := failures.Scan(&season, &failure.MediaFileID, &failure.FilePath, &failure.Error, &failure.RetryAfter); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load intro failures"})
			return
		}
		for i := range seasons {
			if seasons[i].SeasonNumber == season {
				seasons[i].Failures = append(seasons[i].Failures, failure)
			}
		}
	}
	if err := failures.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load intro failures"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"seasons": seasons, "running": introDetectRunning.Load()})
}

// Markers stay until their replacement is stored
func (s *Server) detectSeasonIntrosHandler(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	seasonNumber, err := strconv.Atoi(c.Param("seasonNumber"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid season number"})
		return
	}

	var seasonID uuid.UUID
	var seriesTitle string
	err = s.db.QueryRowContext(s.bgCtx(), `
		SELECT ts.id, m.title
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		JOIN media m ON tv.media_id = m.id
		JOIN libraries l ON l.id = m.library_id
		WHERE tv.media_id = $1 AND ts.season_number = $2 AND l.plugin_id IS NULL
	`, mediaID, seasonNumber).Scan(&seasonID, &seriesTitle)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Season not found"})
		return
	}

	if !introDetectTryAcquire(seasonID) {
		c.JSON(http.StatusConflict, gin.H{"error": "intro_detection_running"})
		return
	}

	slots := s.introDetectSlot()
	select {
	case slots <- struct{}{}:
	default:
		introDetectRelease(seasonID)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "intro_detection_busy"})
		return
	}
	if s.bgCtx().Err() != nil || !s.backgroundWork.Enter() {
		<-slots
		introDetectRelease(seasonID)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Server is stopping"})
		return
	}
	if err := s.resetSeasonAnalysis(c.Request.Context(), seasonID); err != nil {
		s.backgroundWork.Leave()
		<-slots
		introDetectRelease(seasonID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue intro detection"})
		return
	}

	label := fmt.Sprintf("%s season %d", seriesTitle, seasonNumber)
	s.sweepLogf("info", "Intro detection: re-run requested for %s", label)
	go func() {
		defer s.backgroundWork.Leave()
		defer introDetectRelease(seasonID)
		defer func() { <-slots }()
		s.runGuarded(func() { _, _ = s.detectSeasonIntros(seasonID, label) })
	}()
	c.JSON(http.StatusAccepted, gin.H{"status": "started"})
}

func (s *Server) resetSeasonAnalysis(ctx context.Context, seasonID uuid.UUID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, query := range []string{
		`UPDATE media_files SET segments_analysed_at = NULL WHERE id IN (SELECT media_file_id FROM tv_episodes WHERE season_id = $1)`,
		`DELETE FROM intro_analysis_failures WHERE media_file_id IN (SELECT media_file_id FROM tv_episodes WHERE season_id = $1)`,
	} {
		if _, err := tx.ExecContext(ctx, query, seasonID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
