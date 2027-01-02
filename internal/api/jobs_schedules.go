// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scheduled jobs admin surface, with last-run bookkeeping, the schedules and run-now API and the maintenance sweeper

package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var maintenanceRunning atomic.Bool

func (s *Server) sweepLogf(level, format string, args ...any) {
	logbuffer.Logf(level, "backend", format, args...)
}

const jobActivatedSuffix = ".activated"

// Plans the next run a full interval from activation instead of firing on an ancient last-run stamp
func (s *Server) markJobActivated(jobID string) {
	s.writeJobStamp(jobID + jobActivatedSuffix)
}

// The per-key JSON merge keeps concurrent sweeps from clobbering each other
func (s *Server) writeJobStamp(key string) {
	d := database.SQLDialect()
	stamp := d.JSONObject("$1", "$2")
	_, _ = s.db.ExecContext(s.bgCtx(), `
		INSERT INTO app_settings (key, value, updated_at)
		VALUES ('jobs_state', `+stamp+`, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE
		SET value = `+d.JSONMerge("app_settings.value", stamp)+`,
		    updated_at = CURRENT_TIMESTAMP
	`, key, time.Now().UTC().Format(time.RFC3339))
	s.notifySchedules()
}

func (s *Server) jobActivatedAt(jobID string) (time.Time, bool) {
	activated, ok := s.jobLastRuns()[jobID+jobActivatedSuffix]
	return activated, ok
}

func (s *Server) jobLastRuns() map[string]time.Time {
	out := map[string]time.Time{}
	var value []byte
	if err := s.db.QueryRowContext(s.bgCtx(), `SELECT value FROM app_settings WHERE key = 'jobs_state'`).Scan(&value); err != nil {
		return out
	}
	var raw map[string]string
	if json.Unmarshal(value, &raw) != nil {
		return out
	}
	for id, stamp := range raw {
		if ts, err := time.Parse(time.RFC3339, stamp); err == nil {
			out[id] = ts
		}
	}
	return out
}

type jobSchedule struct {
	ID              string         `json:"id"`
	Enabled         bool           `json:"enabled"`
	IntervalMinutes int            `json:"interval_minutes"`
	LastRun         *time.Time     `json:"last_run,omitempty"`
	NextRun         *time.Time     `json:"next_run,omitempty"`
	Running         bool           `json:"running"`
	Paused          bool           `json:"paused,omitempty"`
	Extra           map[string]any `json:"extra,omitempty"`
}

// The later of the last run and the activation stamp
func jobScheduleBase(lastRuns map[string]time.Time, id string) (time.Time, bool) {
	base, ok := lastRuns[id]
	if act, actOk := lastRuns[id+jobActivatedSuffix]; actOk && (!ok || act.After(base)) {
		return act, true
	}
	return base, ok
}

func (s *Server) jobDue(id string, interval time.Duration) bool {
	base, ok := jobScheduleBase(s.jobLastRuns(), id)
	return !ok || time.Since(base) >= interval
}

// Every schedule the admin panel lists beside the library scan, in the order it lists them, and run takes manual for Run now
type periodicJob struct {
	id      string
	enabled func(models.JobsSettings) bool
	hours   func(models.JobsSettings) int
	running func() bool
	paused  func() bool
	extra   func(*Server) map[string]any
	run     func(s *Server, manual bool)
	applies func() bool
}

// Leaves out what the database in use has no need for
func scheduledJobs() []periodicJob {
	return slices.DeleteFunc(slices.Clone(periodicJobs), func(job periodicJob) bool { return job.applies != nil && !job.applies() })
}

var periodicJobs = []periodicJob{
	{
		id:      "cast_sync",
		enabled: func(js models.JobsSettings) bool { return settingsval.BoolDefault(js.CastSyncEnabled, true) },
		hours:   func(js models.JobsSettings) int { return js.CastSyncIntervalHours },
		running: castSyncing.Load,
		extra: func(s *Server) map[string]any {
			if !castSyncing.Load() {
				return nil
			}
			progress, _, _ := s.castProgress()
			return progress
		},
		run: (*Server).runCastSync,
	},
	{
		id:      "certification_sync",
		enabled: func(js models.JobsSettings) bool { return settingsval.BoolDefault(js.CertificationSyncEnabled, true) },
		hours:   func(js models.JobsSettings) int { return js.CertificationSyncIntervalHours },
		running: certificationSyncing.Load,
		run:     func(s *Server, _ bool) { s.runCertificationSync() },
	},
	{
		id:      "trickplay_pregen",
		enabled: func(js models.JobsSettings) bool { return js.TrickplayPregenEnabled },
		hours:   func(js models.JobsSettings) int { return js.TrickplayPregenIntervalHours },
		running: trickplayPregenRunning.Load,
		paused:  func() bool { return trickplayPregenRunning.Load() && trickplayPregenHolding.Load() > 0 },
		extra: func(*Server) map[string]any {
			return map[string]any{
				"done":      trickplayPregenDone.Load(),
				"generated": trickplayPregenGenerated.Load(),
				"total":     trickplayPregenTotal.Load(),
			}
		},
		run: (*Server).sweepTrickplayPregen,
	},
	{
		id:      "intro_detect",
		enabled: func(js models.JobsSettings) bool { return settingsval.BoolDefault(js.IntroDetectEnabled, true) },
		hours:   func(js models.JobsSettings) int { return js.IntroDetectIntervalHours },
		running: introDetectRunning.Load,
		extra: func(*Server) map[string]any {
			extra := map[string]any{
				"seasons_done":    introDetectSeasonsDone.Load(),
				"seasons_total":   introDetectSeasonsTotal.Load(),
				"done":            introDetectEpisodesDone.Load(),
				"total":           introDetectEpisodesTotal.Load(),
				"episodes_marked": introDetectEpisodesMarked.Load(),
			}
			if item := introDetectCurrentItem(); item != "" {
				extra["current_item"] = item
			}
			return extra
		},
		run: (*Server).sweepIntroDetect,
	},
	{
		id:      "lyrics_fetch",
		enabled: func(js models.JobsSettings) bool { return settingsval.BoolDefault(js.LyricsFetchEnabled, true) },
		hours:   func(js models.JobsSettings) int { return js.LyricsFetchIntervalHours },
		running: lyricsFetchRunning.Load,
		paused:  lyricsFetchWaiting.Load,
		extra:   func(*Server) map[string]any { return lyricsFetchProgress() },
		run:     (*Server).sweepTrackLyrics,
	},
	{
		id:      "maintenance",
		enabled: func(js models.JobsSettings) bool { return settingsval.BoolDefault(js.MaintenanceEnabled, true) },
		hours:   func(js models.JobsSettings) int { return js.MaintenanceIntervalHours },
		running: maintenanceRunning.Load,
		run:     func(s *Server, _ bool) { s.runMaintenance() },
	},
	{
		id:      databaseBackupJob,
		enabled: databaseBackupEnabled,
		hours:   func(js models.JobsSettings) int { return js.DatabaseBackupIntervalHours },
		running: databaseBackupRunning.Load,
		extra:   (*Server).databaseBackupExtra,
		run:     (*Server).runDatabaseBackup,
		applies: usesSQLite,
	},
}

// The enable gate lives here so Run now works while a schedule is off, and a disabled one does not advance its stamp
func (s *Server) startPeriodicJob(job periodicJob) {
	s.startPeriodicWorker(30*time.Second, time.Minute, func() {
		js := s.currentJobsSettings()
		if job.enabled(js) && s.jobDue(job.id, time.Duration(job.hours(js))*time.Hour) {
			job.run(s, false)
		}
	})
}

func (j periodicJob) schedule(s *Server, js models.JobsSettings, lastRuns map[string]time.Time) jobSchedule {
	schedule := jobSchedule{
		ID:              j.id,
		Enabled:         j.enabled(js),
		IntervalMinutes: j.hours(js) * 60,
		Running:         j.running(),
	}
	if j.paused != nil {
		schedule.Paused = j.paused()
	}
	if j.extra != nil {
		schedule.Extra = j.extra(s)
	}
	schedule.LastRun, schedule.NextRun = scheduleTimes(lastRuns, j.id, schedule.Enabled, schedule.IntervalMinutes)
	return schedule
}

func (s *Server) startPeriodicWorker(initial, interval time.Duration, run func()) {
	s.startBackground(func() {
		timer := time.NewTimer(initial)
		defer timer.Stop()
		for {
			select {
			case <-s.bgCtx().Done():
				return
			case <-timer.C:
			}
			if s.bgCtx().Err() != nil {
				return
			}
			s.runGuarded(run)
			timer.Reset(interval)
		}
	})
}

func scheduleTimes(lastRuns map[string]time.Time, id string, enabled bool, intervalMinutes int) (*time.Time, *time.Time) {
	var lastPtr *time.Time
	if last, ok := lastRuns[id]; ok {
		lastCopy := last
		lastPtr = &lastCopy
	}
	if !enabled {
		return lastPtr, nil
	}
	base, ok := jobScheduleBase(lastRuns, id)
	if !ok {
		next := time.Now().UTC()
		return lastPtr, &next
	}
	next := base.Add(time.Duration(intervalMinutes) * time.Minute)
	return lastPtr, &next
}

func (s *Server) jobSchedulesPayload() gin.H {
	js := s.currentJobsSettings()
	scanner := s.currentScannerSettings()
	lastRuns := s.jobLastRuns()

	var lastAutoScan sql.NullTime
	_ = s.db.QueryRowContext(s.bgCtx(), `
		SELECT MAX(created_at) FROM library_jobs
		WHERE job_type = 'scan' AND payload->>'source' IN ('auto', 'user_all')
	`).Scan(&lastAutoScan)
	var scanRunning bool
	_ = s.db.QueryRowContext(s.bgCtx(), `
		SELECT EXISTS (SELECT 1 FROM library_jobs WHERE job_type = 'scan' AND status IN ('pending', 'running')
		                 AND payload->>'source' IN ('auto', 'user_all'))
	`).Scan(&scanRunning)

	autoScan := jobSchedule{
		ID:              "auto_scan",
		Enabled:         scanner.AutoScanEnabled(),
		IntervalMinutes: scanner.AutoScanIntervalHours * 60,
		Running:         scanRunning,
	}
	if lastAutoScan.Valid {
		last := lastAutoScan.Time
		autoScan.LastRun = &last
	}
	if scanner.AutoScanEnabled() {
		base := lastAutoScan.Time
		if activated, ok := lastRuns["auto_scan"+jobActivatedSuffix]; ok && activated.After(base) {
			base = activated
		}
		// The scheduler stamps its first pass and waits one interval, so a new install does not scan twice after setup
		if base.IsZero() {
			base = time.Now().UTC()
		}
		next := base.Add(time.Duration(scanner.AutoScanIntervalHours) * time.Hour)
		autoScan.NextRun = &next
	}

	schedules := []jobSchedule{autoScan}
	for _, job := range scheduledJobs() {
		schedules = append(schedules, job.schedule(s, js, lastRuns))
	}
	return gin.H{
		"schedules":         schedules,
		"plugin_activities": s.plugins.Activities(),
		"change_detection":  s.changeDetectionPayload(scanner),
	}
}

func (s *Server) listJobSchedules(c *gin.Context) {
	c.JSON(http.StatusOK, s.jobSchedulesPayload())
}

func (s *Server) schedulesEvent() gin.H {
	event := gin.H{"type": "schedules"}
	maps.Copy(event, s.jobSchedulesPayload())
	return event
}

// Signals that the schedules payload may have changed. Never blocks
func (s *Server) notifySchedules() {
	if s.scheduleDirty == nil {
		return
	}
	select {
	case s.scheduleDirty <- struct{}{}:
	default:
	}
}

// Coalesces signals, skipping rebuilds while nobody is connected and unchanged payloads
func (s *Server) startScheduleBroadcaster() {
	s.startBackground(func() {
		var last []byte
		for {
			select {
			case <-s.bgCtx().Done():
				return
			case _, ok := <-s.scheduleDirty:
				if !ok {
					return
				}
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-s.bgCtx().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if s.bgCtx().Err() != nil {
				return
			}
			select {
			case <-s.scheduleDirty:
			default:
			}
			if s.jobHub == nil || s.jobHub.empty() {
				last = nil
				continue
			}
			payload, err := json.Marshal(s.schedulesEvent())
			if err != nil {
				continue
			}
			if bytes.Equal(payload, last) {
				continue
			}
			last = payload
			s.jobHub.publish(payload)
		}
	})
}

func (s *Server) runJobScheduleNow(c *gin.Context) {
	id := c.Param("id")
	var run func()
	if id == "auto_scan" {
		run = func() {
			if _, err := s.jobs.EnqueueScanAllLibraries(s.bgCtx(), "user_all"); err != nil {
				s.logDebug("scan all libraries: %v", err)
			}
		}
	}
	for _, job := range scheduledJobs() {
		if job.id == id {
			run = func() { job.run(s, true) }
		}
	}
	if run == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Unknown job"})
		return
	}
	if !s.startBackground(run) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Server is stopping"})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "started"})
}

// The startup prunes in NewServer stay as a safety floor
func (s *Server) runMaintenance() {
	if !maintenanceRunning.CompareAndSwap(false, true) {
		return
	}
	s.notifySchedules()
	defer maintenanceRunning.Store(false)
	defer s.writeJobStamp("maintenance")

	transcode.PruneDownloadCache(s.downloadBaseDir(), s.downloadCacheMaxBytes())
	// Leftovers go first, or the cap would evict sets people use while dead ones still count against it
	s.cleanupTrickplaySets()
	s.reconcileTrickplayIndex()
	s.cleanupExtraStills()
	transcode.PruneThumbCache(s.config.MetadataCachePath, transcode.ThumbCacheMaxBytes)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM registration_sessions WHERE expires_at < NOW()`)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM auth_sessions WHERE expires_at < NOW()`)
	// Receipts outlive their tokens so a replay stays recognizable, but not past the token lifetime
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM refresh_rotations WHERE valid_until < NOW() - INTERVAL '`+refreshRotationRetention+`'`)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM password_resets WHERE expires_at < NOW() OR used_at IS NOT NULL`)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM sign_in_events WHERE created_at < NOW() - INTERVAL '90 days'`)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM email_outbox WHERE status = 'sent' AND sent_at < NOW() - INTERVAL '7 days'`)
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM email_outbox WHERE status = 'failed' AND created_at < NOW() - INTERVAL '30 days'`)
	// Only what the in-memory ring can hold is ever restored, so twice that window is enough
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM bandwidth_samples WHERE minute < $1`, time.Now().Unix()/60-2*bandwidthRingMinutes)
	// Reports below MinResumeSeconds create a row without last_played_at, which the live session still needs for a day
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM playback_state WHERE last_played_at IS NULL AND updated_at < NOW() - INTERVAL '1 day'`)
	// Past the horizon the entry has dropped out of Continue watching anyway, so its hide does nothing
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM continue_hidden WHERE hidden_at < NOW() - INTERVAL '`+continueWatchingHorizon+`'`)
	// Two years keeps a year-over-year comparison possible
	_, _ = s.db.ExecContext(s.bgCtx(), `DELETE FROM play_events WHERE started_at < NOW() - INTERVAL '2 years'`)
	// Crashes mid-scan leave rows stuck as running, which the schedules panel would show as an eternal scan
	if rows, err := s.db.QueryContext(s.bgCtx(), `
		UPDATE library_jobs
		SET status = 'failed', completed_at = NOW(), updated_at = NOW()
		WHERE status IN ('running', 'pending') AND updated_at < NOW() - INTERVAL '12 hours'
		RETURNING id
	`); err == nil {
		stalled := 0
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				s.logDebug("job schedules: skipped a row that failed to scan: %v", err)
				continue
			}
			s.broadcastJobByID(id)
			stalled++
		}
		if err := rows.Err(); err == nil && stalled > 0 {
			s.sweepLogf("info", "Maintenance: marked %d stalled jobs as failed", stalled)
			s.notifySchedules()
		}
		rows.Close()
	}
	// The library settings read the last scan and its files with problems from the job, so that one stays
	_, _ = s.db.ExecContext(s.bgCtx(), `
		DELETE FROM library_jobs
		WHERE status IN ('completed', 'failed', 'cancelled') AND created_at < NOW() - INTERVAL '30 days'
			AND id NOT IN (
				SELECT id FROM (
					SELECT id, ROW_NUMBER() OVER (PARTITION BY library_id ORDER BY completed_at DESC) AS place
					FROM library_jobs WHERE job_type = 'scan' AND status = 'completed' AND completed_at IS NOT NULL
				) scans WHERE place = 1
			)
	`)
	s.cleanupOrphanedPeople()
	s.cleanupOrphanedArtists()
	s.pruneStaleIdentities()
	s.localizeStoredGenres()
	s.mergeDuplicateVocabulary()
	s.cleanupOrphanedVocabulary()
}

// Applying metadata replaces link rows wholesale, so unused names would otherwise stay in the filter lists
func (s *Server) cleanupOrphanedVocabulary() {
	for _, vocabulary := range []struct{ table, link, column string }{
		{"genres", "media_genres", "genre_id"},
		{"keywords", "media_keywords", "keyword_id"},
	} {
		result, err := s.db.ExecContext(s.bgCtx(), fmt.Sprintf(`
			DELETE FROM %s
			WHERE NOT EXISTS (SELECT 1 FROM %s l WHERE l.%s = %s.id)
		`, vocabulary.table, vocabulary.link, vocabulary.column, vocabulary.table))
		if err != nil {
			continue
		}
		if removed, err := result.RowsAffected(); err == nil && removed > 0 {
			s.sweepLogf("info", "Maintenance: removed %d unused %s", removed, vocabulary.table)
		}
	}
}

type vocabularyMergeRow struct {
	id    string
	name  string
	links int
}

// Case-colliding keywords and genres one spelling apart would make the read path count one name twice
func (s *Server) mergeDuplicateVocabulary() {
	for _, vocabulary := range []struct {
		table, link, column string
		key                 func(string) string
	}{
		{"genres", "media_genres", "genre_id", metadata.GenreFoldKey},
		{"keywords", "media_keywords", "keyword_id", strings.ToLower},
	} {
		merged, renamed := s.mergeVocabularyTable(vocabulary.table, vocabulary.link, vocabulary.column, vocabulary.key)
		if merged > 0 || renamed > 0 {
			s.sweepLogf("info", "Maintenance: converged %s, merged %d duplicates and renamed %d", vocabulary.table, merged, renamed)
		}
	}
}

func (s *Server) mergeVocabularyTable(table, link, column string, key func(string) string) (merged, renamed int) {
	rows, err := s.db.QueryContext(s.bgCtx(), fmt.Sprintf(`
		SELECT CAST(v.id AS TEXT), v.name, COUNT(l.media_id)
		FROM %s v LEFT JOIN %s l ON l.%s = v.id
		GROUP BY v.id, v.name
	`, table, link, column))
	if err != nil {
		return 0, 0
	}
	groups := map[string][]vocabularyMergeRow{}
	for rows.Next() {
		var row vocabularyMergeRow
		if err := rows.Scan(&row.id, &row.name, &row.links); err != nil {
			s.logDebug("job schedules: skipped a row that failed to scan: %v", err)
			continue
		}
		fold := key(row.name)
		groups[fold] = append(groups[fold], row)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return 0, 0
	}

	for fold, group := range groups {
		if len(group) < 2 {
			continue
		}
		// Canonical spelling wins, then the busiest row, then the smallest id so reruns stay deterministic
		sort.Slice(group, func(i, j int) bool {
			a, b := group[i], group[j]
			aCanonical := a.name == metadata.NormalizeVocabularyName(a.name)
			bCanonical := b.name == metadata.NormalizeVocabularyName(b.name)
			if aCanonical != bCanonical {
				return aCanonical
			}
			if a.links != b.links {
				return a.links > b.links
			}
			return a.id < b.id
		})
		winner := group[0]
		survivors := []vocabularyMergeRow{winner}
		for _, loser := range group[1:] {
			if !s.mergeVocabularyRow(table, link, column, winner.id, loser.id) {
				survivors = append(survivors, loser)
				continue
			}
			merged++
		}
		groups[fold] = survivors
	}

	folds := make([]string, 0, len(groups))
	for fold := range groups {
		folds = append(folds, fold)
	}
	sort.Strings(folds)
	for _, fold := range folds {
		group := groups[fold]
		// Groups still holding several rows wait for the next run, as does a rename onto a taken name
		if len(group) != 1 {
			continue
		}
		row := group[0]
		target := metadata.NormalizeVocabularyName(row.name)
		if target == "" || target == row.name {
			continue
		}
		targetFold := key(target)
		if _, taken := groups[targetFold]; taken && targetFold != fold {
			continue
		}
		if _, err := s.db.ExecContext(s.bgCtx(), fmt.Sprintf(`UPDATE %s SET name = $1 WHERE id = $2`, table), target, row.id); err != nil {
			continue
		}
		delete(groups, fold)
		groups[targetFold] = []vocabularyMergeRow{{id: row.id, name: target, links: row.links}}
		renamed++
	}
	return merged, renamed
}

// Joining the vocabulary table pins the winner placeholder to the id type, which PostgreSQL cannot infer in a bare select list
func (s *Server) mergeVocabularyRow(table, link, column, winnerID, loserID string) bool {
	if _, err := s.db.ExecContext(s.bgCtx(), fmt.Sprintf(`
		INSERT INTO %s (media_id, %s)
		SELECT l.media_id, w.id
		FROM %s l, %s w
		WHERE l.%s = $1 AND w.id = $2
		ON CONFLICT DO NOTHING
	`, link, column, link, table, column), loserID, winnerID); err != nil {
		return false
	}
	if _, err := s.db.ExecContext(s.bgCtx(), fmt.Sprintf(`DELETE FROM %s WHERE %s = $1`, link, column), loserID); err != nil {
		return false
	}
	_, err := s.db.ExecContext(s.bgCtx(), fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, table), loserID)
	return err == nil
}

// The downloaded photo stays in the cache for when the actor returns with another title
func (s *Server) cleanupOrphanedPeople() {
	result, err := s.db.ExecContext(s.bgCtx(), `
		DELETE FROM people
		WHERE NOT EXISTS (SELECT 1 FROM media_cast mc WHERE mc.person_id = people.id)
	`)
	if err != nil {
		return
	}
	if removed, err := result.RowsAffected(); err == nil && removed > 0 {
		s.sweepLogf("info", "Maintenance: removed %d actors without any credits", removed)
	}
}

// Rows younger than a month stay, so a rescan in progress keeps its artists
func (s *Server) cleanupOrphanedArtists() {
	named := map[string]bool{}
	for _, query := range []string{
		`SELECT DISTINCT album_artist FROM media WHERE COALESCE(album_artist, '') <> ''`,
		`SELECT DISTINCT artist FROM media_files WHERE COALESCE(artist, '') <> ''`,
	} {
		rows, err := s.db.QueryContext(s.bgCtx(), query)
		if err != nil {
			s.sweepLogf("warn", "Maintenance: artist cleanup skipped, names could not be read: %v", err)
			return
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err == nil {
				named[metadata.ArtistKey(name)] = true
			}
		}
		err = rows.Err()
		rows.Close()
		// Partial lists would read every artist after the break as orphaned
		if err != nil {
			s.sweepLogf("warn", "Maintenance: artist cleanup skipped, names could not be read: %v", err)
			return
		}
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `SELECT name_key, thumb_path FROM artists WHERE fetched_at < $1`, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		return
	}
	type orphan struct{ key, thumb string }
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.key, &o.thumb); err == nil && !named[o.key] {
			orphans = append(orphans, o)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	removed := 0
	for _, o := range orphans {
		if _, err := s.db.ExecContext(s.bgCtx(), `DELETE FROM artists WHERE name_key = $1`, o.key); err != nil {
			continue
		}
		if o.thumb != "" && mediapath.Within(s.config.MetadataCachePath, o.thumb) {
			_ = os.Remove(o.thumb)
		}
		removed++
	}
	if removed > 0 {
		s.sweepLogf("info", "Maintenance: removed %d artists without any albums or tracks", removed)
	}
}

// Active kids mode rows of a browser stay, so that device comes back locked
func (s *Server) pruneStaleIdentities() {
	for _, statement := range []string{
		`DELETE FROM device_kids_mode WHERE active = FALSE`,
		`DELETE FROM device_kids_mode WHERE device_id LIKE 'dev:%'
			AND NOT EXISTS (SELECT 1 FROM device_tokens dt WHERE 'dev:' || CAST(dt.id AS TEXT) = device_kids_mode.device_id)`,
		`DELETE FROM devices
			WHERE NOT EXISTS (SELECT 1 FROM device_tokens dt WHERE dt.device_id = devices.device_id OR 'dev:' || CAST(dt.id AS TEXT) = devices.device_id)
			AND (devices.device_id LIKE 'dev:%' OR devices.last_seen_at IS NULL OR devices.last_seen_at < NOW() - INTERVAL '180 days')`,
		`DELETE FROM registration_secrets WHERE used_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM registration_sessions rs WHERE rs.registration_secret_id = registration_secrets.id)`,
	} {
		if _, err := s.db.ExecContext(s.bgCtx(), statement); err != nil {
			s.sweepLogf("warn", "Maintenance: identity cleanup failed: %v", err)
		}
	}
}

// Extras that went with their title leave their stills behind, since a cascade delete never reaches the scan that removes the picture
func (s *Server) cleanupExtraStills() {
	rows, err := s.db.QueryContext(s.bgCtx(), `SELECT id FROM media_extras`)
	if err != nil {
		s.sweepLogf("warn", "Maintenance: extra still cleanup skipped, extras could not be read: %v", err)
		return
	}
	defer rows.Close()
	known := map[string]bool{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			s.sweepLogf("warn", "Maintenance: extra still cleanup skipped, an extra could not be read: %v", err)
			return
		}
		known[id.String()] = true
	}
	// Partial lists would read every extra after the break as deleted
	if err := rows.Err(); err != nil {
		s.sweepLogf("warn", "Maintenance: extra still cleanup skipped, extras could not be read: %v", err)
		return
	}
	transcode.CleanupExtraStills(s.config.MetadataCachePath, func(id string) bool { return known[id] })
}

// Removes sets nobody is served, whether left by a rescan, a stopped delete, a disabled library or an unclean run
func (s *Server) cleanupTrickplaySets() {
	flags, err := s.libraryFlags(libraryTrickplayEnabled)
	if err != nil {
		s.sweepLogf("warn", "Maintenance: trickplay cleanup skipped, libraries could not be read: %v", err)
		return
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `SELECT mf.id, m.library_id FROM media_files mf JOIN media m ON m.id = mf.media_id`)
	if err != nil {
		s.sweepLogf("warn", "Maintenance: trickplay cleanup skipped, files could not be read: %v", err)
		return
	}
	defer rows.Close()
	wanted := map[string]bool{}
	for rows.Next() {
		var fileID, libraryID uuid.UUID
		if err := rows.Scan(&fileID, &libraryID); err != nil {
			s.sweepLogf("warn", "Maintenance: trickplay cleanup skipped, a file could not be read: %v", err)
			return
		}
		wanted[fileID.String()] = flags[libraryID]
	}
	// Partial lists would read every file after the break as deleted
	if err := rows.Err(); err != nil {
		s.sweepLogf("warn", "Maintenance: trickplay cleanup skipped, files could not be read: %v", err)
		return
	}
	before := time.Now()
	removed := transcode.CleanupTrickplaySets(s.trickplayBaseDir(), func(fileID string) bool { return wanted[fileID] })
	if _, err := s.forgetTrickplaySets(s.bgCtx(), removed, before); err != nil {
		s.sweepLogf("warn", "Maintenance: removed trickplay sets stay indexed until the reconcile: %v", err)
	}
	if len(removed) > 0 {
		s.sweepLogf("info", "Maintenance: removed %d trickplay sets nobody is served", len(removed))
	}
}
