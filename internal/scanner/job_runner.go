// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Library job queue that claims and dispatches scan and refresh jobs, plus the automatic scan scheduler

package scanner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/google/uuid"
)

type jobClaim struct {
	libraryID uuid.UUID
}

// Only jobs on one library race on its rows, since the metadata throttles already share each provider's interval between workers
func claimsConflict(a, b jobClaim) bool {
	return a.libraryID == b.libraryID
}

func (r *Scanner) releaseClaim(jobID uuid.UUID) {
	r.claimMu.Lock()
	delete(r.running, jobID)
	delete(r.cancels, jobID)
	r.claimMu.Unlock()
	r.progressMu.Lock()
	delete(r.progressWritten, jobID)
	r.progressMu.Unlock()
}

const jobProgressInterval = time.Second

// Reports whether the job may write progress again, marking it written when it may
func (r *Scanner) progressDue(jobID uuid.UUID) bool {
	now := time.Now()
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if written, ok := r.progressWritten[jobID]; ok && now.Sub(written) < jobProgressInterval {
		return false
	}
	r.progressWritten[jobID] = now
	return true
}

func (r *Scanner) updateJobProgress(jobID uuid.UUID, progress int, currentItem string) {
	if !r.progressDue(jobID) {
		return
	}
	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	_, _ = r.deps.DB.Exec(`
		UPDATE library_jobs
		SET progress = $2, current_item = $3, updated_at = NOW()
		WHERE id = $1
	`, jobID, progress, currentItem)

	r.deps.BroadcastJobByID(jobID)
}

func (r *Scanner) autoScanLoop() {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-r.quit:
			return
		case <-timer.C:
			if err := r.enqueueAutomaticScansIfDue(r.ctx); err != nil {
				r.deps.LogDebug("auto scan scheduler: %v", err)
			}
			timer.Reset(time.Minute)
		}
	}
}

func (r *Scanner) enqueueAutomaticScansIfDue(ctx context.Context) error {
	settings := r.deps.CurrentScannerSettings()
	if !settings.AutoScanEnabled() {
		return nil
	}

	interval := time.Duration(settings.AutoScanIntervalHours) * time.Hour
	var lastAuto sql.NullTime
	if err := r.deps.DB.QueryRowContext(ctx, `
		SELECT MAX(created_at)
		FROM library_jobs
		WHERE job_type = 'scan' AND payload->>'source' IN ('auto', 'user_all')
	`).Scan(&lastAuto); err != nil {
		return err
	}
	base := lastAuto.Time
	if activated, ok := r.deps.JobActivatedAt("auto_scan"); ok && activated.After(base) {
		base = activated
	}
	// Fresh installs have just scanned every library they added, so the first automatic scan waits one interval
	if base.IsZero() {
		r.deps.MarkJobActivated("auto_scan")
		return nil
	}
	if time.Since(base) < interval {
		return nil
	}

	enqueued, err := r.EnqueueScanAllLibraries(ctx, "auto")
	if enqueued > 0 {
		r.deps.LogDebug("auto scan scheduler: queued %d library scans", enqueued)
	}
	return err
}

func (r *Scanner) EnqueueScanAllLibraries(ctx context.Context, source string) (int, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `SELECT id FROM libraries ORDER BY created_at`)
	if err != nil {
		return 0, err
	}
	var libraries []uuid.UUID
	for rows.Next() {
		var libraryID uuid.UUID
		if err := rows.Scan(&libraryID); err != nil {
			r.deps.LogDebug("auto scan scheduler: skipped a row that failed to scan: %v", err)
			continue
		}
		libraries = append(libraries, libraryID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	enqueued := 0
	for _, libraryID := range libraries {
		_, added, err := r.EnqueueScan(ctx, libraryID, ScanRequest{Source: source})
		if err != nil {
			return enqueued, err
		}
		if added {
			enqueued++
		}
	}
	return enqueued, nil
}

// Paths are relative to the media root and none means the whole library. ChangedAt stays zero when nobody knows when they changed
type ScanRequest struct {
	Source    string
	Paths     []string
	ChangedAt time.Time
}

// Reports whether the request added work
func (r *Scanner) EnqueueScan(ctx context.Context, libraryID uuid.UUID, request ScanRequest) (uuid.UUID, bool, error) {
	source, paths := request.Source, cleanScanPaths(request.Paths)
	lock := database.SQLDialect().LockRowClause()
	tx, err := r.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Holding the library row serializes two requests for one library, which would otherwise both insert a pending scan
	var locked uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT id FROM libraries WHERE id = $1 `+lock, libraryID).Scan(&locked); err != nil {
		return uuid.Nil, false, err
	}
	if source == "auto" || source == "user_all" {
		var running uuid.UUID
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM library_jobs
			WHERE library_id = $1 AND job_type = 'scan' AND status = 'running' AND payload->>'paths' IS NULL
			LIMIT 1
		`, libraryID).Scan(&running)
		if err == nil {
			return running, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, false, err
		}
	}

	if len(paths) > 0 && !request.ChangedAt.IsZero() {
		running, err := coveringScan(ctx, tx, libraryID, paths, request.ChangedAt)
		if err != nil {
			return uuid.Nil, false, err
		}
		if running != uuid.Nil {
			return running, false, tx.Commit()
		}
	}

	var pendingID uuid.UUID
	var raw []byte
	err = tx.QueryRowContext(ctx, `
		SELECT id, payload FROM library_jobs
		WHERE library_id = $1 AND job_type = 'scan' AND status = 'pending'
		ORDER BY created_at
		LIMIT 1 `+lock, libraryID).Scan(&pendingID, &raw)
	switch {
	case err == nil:
		payload, added := mergeScanPayload(settingsval.JSONMap(raw), source, paths)
		if !added {
			return pendingID, false, nil
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return uuid.Nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE library_jobs SET payload = $2, updated_at = NOW() WHERE id = $1
		`, pendingID, string(encoded)); err != nil {
			return uuid.Nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return uuid.Nil, false, err
		}
		r.deps.BroadcastJobByID(pendingID)
		return pendingID, true, nil
	case !errors.Is(err, sql.ErrNoRows):
		return uuid.Nil, false, err
	}

	payload := map[string]any{"source": source}
	if len(paths) > 0 {
		payload["paths"] = paths
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return uuid.Nil, false, err
	}
	jobID := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO library_jobs (id, library_id, job_type, status, payload) VALUES ($1, $2, 'scan', 'pending', $3)
	`, jobID, libraryID, string(encoded)); err != nil {
		return uuid.Nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil, false, err
	}
	r.deps.BroadcastJobByID(jobID)
	r.deps.NotifySchedules()
	return jobID, true, nil
}

// Whole-library scans that started after the change read it anyway. The folders are noted on the job, which queues them again when it does not complete
func coveringScan(ctx context.Context, tx *sql.Tx, libraryID uuid.UUID, paths []string, changedAt time.Time) (uuid.UUID, error) {
	var id uuid.UUID
	var raw []byte
	var startedAt sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT id, payload, started_at FROM library_jobs
		WHERE library_id = $1 AND job_type = 'scan' AND status = 'running' AND payload->>'paths' IS NULL
		LIMIT 1
	`, libraryID).Scan(&id, &raw, &startedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil || !startedAt.Valid || !startedAt.Time.After(changedAt) {
		return uuid.Nil, err
	}
	payload := settingsval.JSONMap(raw)
	payload["covers"] = cleanScanPaths(append(payloadPaths(payload, "covers"), paths...))
	encoded, err := json.Marshal(payload)
	if err != nil {
		return uuid.Nil, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE library_jobs SET payload = $2 WHERE id = $1 AND status = 'running'`, id, string(encoded))
	if err != nil {
		return uuid.Nil, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return uuid.Nil, err
	}
	return id, nil
}

// Whole-library scans cover every folder, so they absorb folders and take over a scan that only had folders
func mergeScanPayload(pending map[string]any, source string, paths []string) (map[string]any, bool) {
	queued := scanPathsOf(pending)
	if len(queued) == 0 {
		return pending, false
	}
	if len(paths) == 0 {
		return map[string]any{"source": source}, true
	}
	merged := cleanScanPaths(append(append([]string{}, queued...), paths...))
	if len(merged) == len(queued) {
		return pending, false
	}
	pending["paths"] = merged
	return pending, true
}

// Folders an interrupted scan was asked for are queued again, since no event will report them a second time
func (r *Scanner) resetStaleRunningJobs() {
	rows, err := r.deps.DB.Query(`
		UPDATE library_jobs
		SET status = 'failed',
		    logs = COALESCE(logs, '') || $1,
		    completed_at = NOW(),
		    updated_at = NOW()
		WHERE status = 'running'
		RETURNING id, library_id, job_type, payload
	`, "\nInterrupted: server restarted")
	if err != nil {
		r.deps.LogDebug("job runner: failed to reset stale jobs: %v", err)
		return
	}
	type interrupted struct {
		library uuid.UUID
		paths   []string
	}
	var requeue []interrupted
	for rows.Next() {
		var id, libraryID uuid.UUID
		var jobType string
		var payload []byte
		if err := rows.Scan(&id, &libraryID, &jobType, &payload); err != nil {
			r.deps.LogDebug("job runner: skipped a row that failed to scan: %v", err)
			continue
		}
		r.deps.BroadcastJobByID(id)
		stored := settingsval.JSONMap(payload)
		if paths := append(scanPathsOf(stored), payloadPaths(stored, "covers")...); jobType == "scan" && len(paths) > 0 {
			requeue = append(requeue, interrupted{library: libraryID, paths: paths})
		}
	}
	if err := rows.Err(); err != nil {
		r.deps.LogDebug("job runner: failed to reset stale jobs: %v", err)
	}
	rows.Close()
	for _, job := range requeue {
		if _, _, err := r.EnqueueScan(r.ctx, job.library, ScanRequest{Source: "changes", Paths: job.paths}); err != nil {
			r.deps.LogDebug("job runner: could not queue the interrupted folders again: %v", err)
		}
	}
}

func (r *Scanner) loop() {
	for {
		select {
		case <-r.quit:
			return
		default:
		}

		job, err := r.claimNextJob(r.ctx)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.deps.LogDebug("job runner: %v", err)
			time.Sleep(time.Second)
			continue
		}
		if job != nil {
			r.deps.BroadcastJobByID(job.ID)
			r.deps.NotifySchedules()
		}

		if job == nil {
			select {
			case <-r.quit:
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}

		r.processJob(job)
	}
}

// Claims the oldest pending job that does not conflict with the currently running set
func (r *Scanner) claimNextJob(ctx context.Context) (*models.LibraryJob, error) {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()

	tx, err := r.deps.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		SELECT `+JobColumns+`
		FROM `+JobTables+`
		WHERE j.status = 'pending'
		ORDER BY j.created_at
		`+database.SQLDialect().ClaimRowClause("j")+`
		LIMIT 50
	`)
	if err != nil {
		return nil, err
	}

	var candidates []*models.LibraryJob
	for rows.Next() {
		job, err := ScanJob(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, &job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, job := range candidates {
		claim := jobClaim{libraryID: job.LibraryID}
		conflicted := false
		for _, active := range r.running {
			if claimsConflict(claim, active) {
				conflicted = true
				break
			}
		}
		if conflicted {
			continue
		}

		result, err := tx.ExecContext(ctx, `
			UPDATE library_jobs
			SET status = 'running', started_at = NOW(), updated_at = NOW()
			WHERE id = $1 AND status = 'pending'
		`, job.ID)
		if err != nil {
			return nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			continue
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		r.running[job.ID] = claim
		return job, nil
	}

	return nil, nil
}

// ends holds the byte offset after each entry, since a message may itself span lines
type runningJobLog struct {
	text strings.Builder
	ends []int
}

func (r *Scanner) jobLogWriter(log *runningJobLog) jobLogger {
	return func(level, message string) {
		r.logMu.Lock()
		log.text.WriteString(time.Now().UTC().Format(time.RFC3339))
		log.text.WriteString(" - ")
		log.text.WriteString(message)
		log.text.WriteRune('\n')
		log.ends = append(log.ends, log.text.Len())
		r.logMu.Unlock()

		if level == "debug" && !r.deps.DebugEnabled() {
			return
		}
		logbuffer.Log(level, "backend", message)
	}
}

func (r *Scanner) beginJobLog(jobID uuid.UUID) *runningJobLog {
	log := &runningJobLog{}
	r.logMu.Lock()
	r.jobLogs[jobID] = log
	r.logMu.Unlock()
	return log
}

func (r *Scanner) endJobLog(jobID uuid.UUID) string {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	log, ok := r.jobLogs[jobID]
	if !ok {
		return ""
	}
	delete(r.jobLogs, jobID)
	return log.text.String()
}

// What a running job has logged so far and how many entries that is
func (r *Scanner) JobLog(jobID uuid.UUID) (string, int, bool) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	log, ok := r.jobLogs[jobID]
	if !ok {
		return "", 0, false
	}
	return log.text.String(), len(log.ends), true
}

// Entries logged after the first from ones, each with its line break, and the total count
func (r *Scanner) JobLogSince(jobID uuid.UUID, from int) ([]string, int, bool) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	log, ok := r.jobLogs[jobID]
	if !ok {
		return nil, 0, false
	}
	total := len(log.ends)
	text := log.text.String()
	var entries []string
	for i := max(from, 0); i < total; i++ {
		start := 0
		if i > 0 {
			start = log.ends[i-1]
		}
		entries = append(entries, text[start:log.ends[i]])
	}
	return entries, total, true
}

func (r *Scanner) processJob(job *models.LibraryJob) {
	ctx, cancel := context.WithCancelCause(r.ctx)
	r.claimMu.Lock()
	r.cancels[job.ID] = cancel
	r.claimMu.Unlock()
	defer cancel(nil)
	defer r.releaseClaim(job.ID)
	libraryName := job.LibraryName
	if libraryName == "" {
		libraryName = job.LibraryID.String()
	}
	writeLog := r.jobLogWriter(r.beginJobLog(job.ID))
	status := "completed"
	var tally *scanTally
	defer func() {
		if rec := recover(); rec != nil {
			status = "failed"
			writeLog.Errorf("Job panicked: %v", rec)
			r.deps.LogDebug("job runner panic on job %s: %v\n%s", job.ID, rec, debug.Stack())
		}
		var stored []byte
		if err := r.deps.DB.QueryRow(`
			UPDATE library_jobs
			SET status = $2, updated_at = NOW(), completed_at = NOW(), logs = $3, result = $4,
			    progress = 100, current_item = ''
			WHERE id = $1
			RETURNING payload
		`, job.ID, status, r.endJobLog(job.ID), tally.encoded()).Scan(&stored); err != nil {
			r.deps.LogDebug("job runner: failed to update job status: %v", err)
		}
		if covered := payloadPaths(settingsval.JSONMap(stored), "covers"); status != "completed" && len(covered) > 0 {
			// Shutdowns end the scan too, and the folders have to outlive them
			if _, _, err := r.EnqueueScan(context.WithoutCancel(r.ctx), job.LibraryID, ScanRequest{Source: "changes", Paths: covered}); err != nil {
				r.deps.LogDebug("job runner: could not queue the changed folders again: %v", err)
			}
		}
		if r.deps.LibraryChanged != nil {
			r.deps.LibraryChanged(job.LibraryID)
		}
		r.deps.BroadcastJobByID(job.ID)
		r.deps.NotifySchedules()

		payload := map[string]any{
			"job_id":       job.ID.String(),
			"job_type":     job.JobType,
			"library_id":   job.LibraryID.String(),
			"library_name": libraryName,
			"status":       status,
		}
		r.emit("job.completed", payload)
		if job.JobType == "scan" && status == "completed" {
			r.emit("scan.completed", payload)
		}
	}()

	var jobErr error
	switch job.JobType {
	case "scan":
		writeLog.Infof("Starting scan for library %s", libraryName)
		r.updateJobProgress(job.ID, 0, "Starting...")
		tally = &scanTally{}
		jobErr = r.runScanJob(ctx, job, tally, writeLog, func(progress int, currentItem string) {
			r.updateJobProgress(job.ID, progress, currentItem)
		})
	case "metadata_refresh":
		writeLog.Infof("Starting metadata refresh for library %s", libraryName)
		r.updateJobProgress(job.ID, 0, "Starting...")
		jobErr = r.runMetadataRefreshJob(ctx, job, writeLog, func(progress int, currentItem string) {
			r.updateJobProgress(job.ID, progress, currentItem)
		})
	case "metadata_review_retry":
		writeLog.Infof("Starting metadata retry for library %s", libraryName)
		r.updateJobProgress(job.ID, 0, "Starting...")
		jobErr = r.runMetadataReviewRetryJob(ctx, job, writeLog, func(progress int, currentItem string) {
			r.updateJobProgress(job.ID, progress, currentItem)
		})
	case "series_episode_refresh":
		writeLog.Infof("Starting episode refresh for library %s", libraryName)
		r.updateJobProgress(job.ID, 0, "Starting...")
		jobErr = r.runSeriesEpisodeRefreshJob(ctx, job, writeLog, func(progress int, currentItem string) {
			r.updateJobProgress(job.ID, progress, currentItem)
		})
	default:
		jobErr = fmt.Errorf("unsupported job type: %s", job.JobType)
	}

	switch {
	case ctx.Err() != nil:
		status = "cancelled"
		writeLog.Warnf("Job cancelled: %v", context.Cause(ctx))
	case jobErr != nil:
		status = "failed"
		writeLog.Errorf("Job failed: %v", jobErr)
	default:
		writeLog.Infof("Job completed")
	}
}

type progressReporter func(progress int, currentItem string)

func (r *Scanner) emit(event string, payload map[string]any) {
	if r.deps.Emit != nil {
		r.deps.Emit(event, payload)
	}
}

// Fired once for every new top-level item, whatever the library type
func (r *Scanner) emitMediaAdded(library *models.Library, mediaID uuid.UUID, title, mediaType string) {
	r.emit("media.added", map[string]any{
		"media_id":     mediaID.String(),
		"title":        title,
		"media_type":   mediaType,
		"library_id":   library.ID.String(),
		"library_name": library.Name,
	})
}

func LibraryMetadataLookupsEnabled(library *models.Library) bool {
	if library == nil {
		return true
	}
	if libraryWithoutProviders(library) {
		return false
	}
	if library.MetadataSettings == nil {
		return true
	}
	return settingsval.BoolDefault(library.MetadataSettings.LookupsEnabled, true)
}

func libraryWithoutProviders(library *models.Library) bool {
	return strings.EqualFold(library.LibraryType, "other")
}

func (r *Scanner) runScanJob(ctx context.Context, job *models.LibraryJob, tally *scanTally, logf jobLogger, report progressReporter) error {
	library, err := r.deps.LoadLibrary(job.LibraryID)
	if err != nil {
		return err
	}
	if library.PluginID != "" {
		return r.syncPluginLibrary(ctx, library, tally, logf, report)
	}
	if len(library.Paths) == 0 {
		return errors.New("library has no content paths")
	}

	cache := &scanDiscovery{dirs: map[string][]os.DirEntry{}, walks: map[string][]discoveredFile{}, report: report, tally: tally}
	ctx = context.WithValue(ctx, scanDiscoveryKey{}, cache)
	if paths := scanPathsOf(job.Payload); len(paths) > 0 {
		cache.scope = r.resolveScanScope(ctx, library, paths, logf)
		if cache.scope.empty() {
			logf.Infof("Nothing to scan, none of the changed folders belong to this library")
			return nil
		}
		cache.scope.describe(logf)
	}
	scanStart := time.Now()
	if report != nil {
		report(0, "Checking renamed media...")
	}
	// Only a changed folder list releases anything, and that always asks for a scan of the whole library
	if cache.scope == nil {
		if err := r.claimReleasedFolders(ctx, library, logf); err != nil {
			return err
		}
	}
	if err := r.relocateMovedFiles(ctx, library, logf); err != nil {
		return err
	}
	var scanErr error
	switch {
	case strings.EqualFold(library.LibraryType, "tv"):
		scanErr = r.scanTVLibrary(ctx, library, logf, report)
	case mediatype.IsAudioLibrary(library.LibraryType):
		scanErr = r.scanMusicLibrary(ctx, library, logf, report)
	case strings.EqualFold(library.LibraryType, "documentary"):
		scanErr = r.scanDocumentaryLibrary(ctx, library, logf, report)
	default:
		scanErr = r.scanGenericLibrary(ctx, library, logf, report)
	}
	if scanErr != nil {
		return scanErr
	}
	if err := r.scanExtras(ctx, library, logf); err != nil {
		if ctx.Err() != nil {
			return err
		}
		logf.Warnf("Could not update trailers and extras: %v", err)
	}
	if err := r.rememberFileFingerprints(ctx, library, logf); err != nil {
		return err
	}

	// The retry runs first because it is what gives a series the provider id the episode heal needs
	if LibraryMetadataLookupsEnabled(library) {
		if err := r.retryUnmatchedLibraryMetadata(ctx, library, logf, report, scanStart.Add(-metadataRetryBackoff)); err != nil {
			if ctx.Err() != nil {
				return err
			}
			logf.Warnf("Post-scan metadata retry failed: %v", err)
		}
	} else if libraryWithoutProviders(library) {
		logf.Infof("This library type has no metadata providers; skipping metadata retry")
	} else if cache.scope == nil {
		logf.Infof("Online metadata lookups are disabled for this library; skipping metadata retry")
		var pending int
		_ = r.deps.DB.QueryRow(`
			SELECT COUNT(*) FROM media
			WHERE library_id = $1 AND metadata_status = 'pending' AND metadata_locked = FALSE
		`, library.ID).Scan(&pending)
		if pending > 0 {
			r.deps.AlertCoded("warn",
				fmt.Sprintf("Library %s has %d items waiting for metadata, but online lookups are disabled in its settings", library.Name, pending),
				"alerts.metadataLookupsDisabled",
				map[string]string{"library": library.Name, "count": strconv.Itoa(pending)})
		}
	}

	// The retry hands out the provider ids the replacement pass matches items on
	r.carryHistoryToReplacedFiles(ctx, library, logf)
	r.tallyFileProblems(ctx, library, tally, logf)

	if strings.EqualFold(library.LibraryType, "tv") || strings.EqualFold(library.LibraryType, "documentary") {
		r.healIncompleteEpisodes(ctx, library, logf, scanStart.Add(-metadataRetryBackoff))
	}
	return ctx.Err()
}
