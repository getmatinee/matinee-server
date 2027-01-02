// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Playback progress endpoints for per-file state, offline batch sync, Continue watching and per-media summaries

package api

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type PlaybackStateRequest struct {
	MediaFileID        string  `json:"media_file_id" binding:"required"`
	CurrentTimeSeconds float64 `json:"current_time_seconds"`
	Watched            bool    `json:"watched"`
	Paused             bool    `json:"paused"`
	Stopped            bool    `json:"stopped"`
	AttemptID          string  `json:"attempt_id"`
}

type PlaybackStateResponse struct {
	MediaFileID        string     `json:"media_file_id"`
	CurrentTimeSeconds float64    `json:"current_time_seconds"`
	DurationSeconds    *float64   `json:"duration_seconds,omitempty"`
	Watched            bool       `json:"watched"`
	LastPlayedAt       *time.Time `json:"last_played_at,omitempty"`
}

type PlaybackRulesResponse struct {
	MinResumeSeconds        int     `json:"min_resume_seconds"`
	WatchedThresholdPercent float64 `json:"watched_threshold_percent"`
	MusicPlayMinimum        int     `json:"music_play_minimum_seconds"`
	MusicResumeMinimum      int     `json:"music_resume_minimum_duration_seconds"`
}

func (s *Server) playbackRules() PlaybackRulesResponse {
	settings := s.currentServerSettings()
	return PlaybackRulesResponse{
		MinResumeSeconds:        settings.MinResumeSeconds,
		WatchedThresholdPercent: settings.WatchedThresholdPercent,
		MusicPlayMinimum:        musicPlayMinimum,
		MusicResumeMinimum:      musicResumeMinimumDuration,
	}
}

func (s *Server) getPlaybackRules(c *gin.Context) {
	c.JSON(http.StatusOK, s.playbackRules())
}

func (s *Server) fileDurationAndType(fileID uuid.UUID) (float64, string) {
	var dur sql.NullInt32
	var mediaType string
	if err := s.db.QueryRow(`
		SELECT mf.duration_seconds, m.media_type
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		WHERE mf.id = $1
	`, fileID).Scan(&dur, &mediaType); err != nil {
		return 0, ""
	}
	if !dur.Valid || dur.Int32 <= 0 {
		return 0, mediaType
	}
	return float64(dur.Int32), mediaType
}

func computeWatched(currentTime, duration float64, rules PlaybackRulesResponse) bool {
	if duration <= 0 {
		return false
	}
	return currentTime/duration >= rules.WatchedThresholdPercent/100
}

// Music draws the line far lower, because a whole song is often shorter than the resume minimum
func shouldSavePlayback(currentTime float64, mediaType string, rules PlaybackRulesResponse) bool {
	if mediatype.IsMusic(mediaType) {
		return currentTime >= musicPlayMinimum
	}
	return currentTime >= float64(rules.MinResumeSeconds)
}

func (s *Server) getPlaybackState(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	mediaFileID := c.Param("media_file_id")
	fileID, err := uuid.Parse(mediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}

	if !s.requestCanAccessMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	var state PlaybackStateResponse
	var currentTime sql.NullFloat64
	var lastPlayedAt sql.NullTime
	err = s.db.QueryRow(`
		SELECT `+s.resumePositionExpr("ps", "m", "mf")+`, ps.watched, ps.last_played_at
		FROM playback_state ps
		JOIN media_files mf ON mf.id = ps.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE ps.user_id = $1 AND ps.media_file_id = $2
	`, parsedUserID, fileID).Scan(&currentTime, &state.Watched, &lastPlayedAt)

	if err == sql.ErrNoRows {
		c.JSON(http.StatusOK, PlaybackStateResponse{
			MediaFileID:        mediaFileID,
			CurrentTimeSeconds: 0,
			Watched:            false,
		})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	state.MediaFileID = mediaFileID
	if currentTime.Valid {
		state.CurrentTimeSeconds = currentTime.Float64
	}
	if lastPlayedAt.Valid {
		state.LastPlayedAt = &lastPlayedAt.Time
	}
	if dur, _ := s.fileDurationAndType(fileID); dur > 0 {
		state.DurationSeconds = &dur
	}

	c.JSON(http.StatusOK, state)
}

func (s *Server) pauseExpired(userID, fileID uuid.UUID, mediaType string) bool {
	settings := s.currentServerSettings()
	limit := settings.MaxPauseMinutesVideo
	if mediatype.IsAlbum(mediaType) {
		limit = settings.MaxPauseMinutesAudio
	}
	if limit <= 0 {
		return false
	}
	var pausedSince sql.NullTime
	if err := s.db.QueryRow(`
		SELECT paused_since FROM playback_state WHERE user_id = $1 AND media_file_id = $2
	`, userID, fileID).Scan(&pausedSince); err != nil || !pausedSince.Valid {
		return false
	}
	return time.Since(pausedSince.Time) > time.Duration(limit)*time.Minute
}

// Two reported positions count as the same one when they differ by less than this many seconds
const samePositionSeconds = 1

func resumesSession(paused, position, storedPosition string) string {
	return "(NOT " + paused + " OR ABS(" + position + " - COALESCE(" + storedPosition + ", 0)) >= " +
		strconv.Itoa(samePositionSeconds) + ")"
}

var reportResumesSession = resumesSession(
	"EXCLUDED.paused", "EXCLUDED.current_time_seconds", "playback_state.current_time_seconds")

// Spliced into every write that retires a row. The backdated heartbeat drops the row out of the active-streams window at once
const endedSessionColumns = `
		stopped_at = NOW(),
		paused = FALSE,
		paused_since = NULL,
		updated_at = NOW() - INTERVAL '` + activeStreamsWindow + `'`

// Only a genuine revival clears the stop stamp, and a stopped row never starts the pause clock, which would buy it another pause limit
var liveSessionColumns = `
		paused = EXCLUDED.paused,
		paused_since = CASE
			WHEN EXCLUDED.paused AND NOT playback_state.paused
			  AND (playback_state.stopped_at IS NULL OR ` + reportResumesSession + `) THEN NOW()
			WHEN NOT EXCLUDED.paused THEN NULL
			ELSE playback_state.paused_since
		END,
		stopped_at = CASE WHEN ` + reportResumesSession + ` THEN NULL ELSE playback_state.stopped_at END,
		updated_at = NOW()`

const startedSessionColumns = `
		paused = EXCLUDED.paused,
		paused_since = CASE WHEN EXCLUDED.paused THEN NOW() END,
		stopped_at = NULL,
		updated_at = NOW()`

// Devices play one thing at a time, so without this a track switch counts as two live streams for a full window
func (s *Server) retireOtherDeviceStreams(userID uuid.UUID, deviceID string, fileID uuid.UUID) error {
	if deviceID == "" {
		return nil
	}
	rows, err := s.db.Query(`
		UPDATE playback_state
		SET `+endedSessionColumns+`
		WHERE user_id = $1 AND device_id = $2 AND media_file_id <> $3
		  AND updated_at > NOW() - INTERVAL '`+activeStreamsWindow+`'
		RETURNING media_file_id
	`, userID, deviceID, fileID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var retiredFiles []uuid.UUID
	for rows.Next() {
		var retired uuid.UUID
		if err := rows.Scan(&retired); err != nil {
			return err
		}
		retiredFiles = append(retiredFiles, retired)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, retired := range retiredFiles {
		attempt := s.playback.forgetFile(userID, retired)
		s.recordPlaybackAttempt(userID.String(), retired.String(), attempt, "superseded")
		s.releaseStreamAdmission(userID, retired)
	}
	return nil
}

// Paused reports on a stopped row are keep-alives, and only the live handler asks, since the offline batch sync must never be bounced
func (s *Server) isEndedSessionKeepAlive(userID, fileID uuid.UUID, req PlaybackStateRequest) bool {
	if req.Stopped || !req.Paused {
		return false
	}
	var keepAlive sql.NullBool
	err := s.db.QueryRow(`
		SELECT stopped_at IS NOT NULL AND NOT `+resumesSession("$3", "$4", "current_time_seconds")+`
		FROM playback_state
		WHERE user_id = $1 AND media_file_id = $2
	`, userID, fileID, req.Paused, req.CurrentTimeSeconds).Scan(&keepAlive)
	return err == nil && keepAlive.Valid && keepAlive.Bool
}

// $6 is the paused flag, $7 ends the session and $8 lets the report move watched and last_played_at
func playbackUpsert(sessionColumns string) string {
	return `
		INSERT INTO playback_state (user_id, media_file_id, device_id, current_time_seconds, watched, paused, paused_since, stopped_at, last_played_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $6 THEN NOW() END, CASE WHEN $7 THEN NOW() END, CASE WHEN $8 THEN NOW() END,
			CASE WHEN $7 THEN NOW() - INTERVAL '` + activeStreamsWindow + `' ELSE NOW() END)
		ON CONFLICT (user_id, media_file_id)
		DO UPDATE SET
			device_id = EXCLUDED.device_id,
			current_time_seconds = EXCLUDED.current_time_seconds,
			watched = CASE WHEN $8 THEN EXCLUDED.watched ELSE playback_state.watched END,
			last_played_at = CASE WHEN $8 THEN NOW() ELSE playback_state.last_played_at END,` + sessionColumns
}

// Clients read the "status" verdicts. A keep-alive for an ended session writes nothing
func (s *Server) updatePlaybackState(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req PlaybackStateRequest
	if !bindJSON(c, &req) {
		return
	}

	fileID, err := s.parseCurrentFile(c, req.MediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}

	if !s.requestCanAccessMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}
	if s.isExtraFile(fileID) {
		s.reportExtraPlayback(c, parsedUserID, fileID, req)
		return
	}

	rules := s.playbackRules()
	duration, mediaType := s.fileDurationAndType(fileID)
	deviceID, _ := requestDeviceID(c)
	releaseDevice := s.playback.holdDevice(parsedUserID, deviceID)
	defer releaseDevice()
	watched := req.Watched
	if duration > 0 {
		watched = computeWatched(req.CurrentTimeSeconds, duration, rules)
	}

	stop, err := s.playbackStop(c.Request.Context(), parsedUserID.String(), fileID.String())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check playback state"})
		return
	}
	if stop.active() && !stop.resumed {
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": "stopped"})
		return
	}

	// The hold reaches past the write below, or a report that passed this check could land later
	release := s.holdPlaybackAttempt(parsedUserID.String(), fileID.String())
	defer release()
	if !s.attemptIsCurrent(parsedUserID.String(), fileID.String(), req.AttemptID) {
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": "superseded"})
		return
	}
	fresh, ended := s.playbackAttemptState(parsedUserID.String(), fileID.String(), req.AttemptID)
	finalOutgoingStop := req.Stopped && ended == "superseded"
	if ended != "" && !finalOutgoingStop {
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": ended})
		return
	}

	if !fresh && s.isEndedSessionKeepAlive(parsedUserID, fileID, req) {
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": "ended"})
		return
	}

	// Stops and expired pauses end the session the same way, so both take the ended-row stamp
	expired := !fresh && req.Paused && !req.Stopped && s.pauseExpired(parsedUserID, fileID, mediaType)
	terminal := req.Stopped || expired
	paused := req.Paused && !terminal

	// Below the durable line only the playhead and the heartbeat move, so watched and last_played_at stay put
	durable := mediatype.IsAudiobook(mediaType) || shouldSavePlayback(req.CurrentTimeSeconds, mediaType, rules) || watched

	sessionColumns := liveSessionColumns
	if fresh {
		sessionColumns = startedSessionColumns
	}
	if terminal {
		sessionColumns = endedSessionColumns
	}
	key := playEventKey{userID: parsedUserID, fileID: fileID}
	mark := playbackMark{at: time.Now(), deviceID: deviceID, attemptID: req.AttemptID, paused: paused, durable: durable, watched: watched}
	if s.playback.writeDue(key, mark, terminal) {
		_, err = s.db.Exec(playbackUpsert(sessionColumns),
			parsedUserID, fileID, deviceID, req.CurrentTimeSeconds, watched, paused, terminal, durable)
		if err != nil {
			s.playback.forgetFile(parsedUserID, fileID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update playback state"})
			return
		}
		if !terminal && s.playback.switchedFile(parsedUserID, deviceID, fileID) {
			if err := s.retireOtherDeviceStreams(parsedUserID, deviceID, fileID); err != nil {
				s.playback.forget(parsedUserID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update playback state"})
				return
			}
		}
		reason := ""
		if expired {
			reason = "paused"
		} else if req.Stopped {
			reason = "ended"
		}
		s.recordPlaybackAttempt(parsedUserID.String(), fileID.String(), req.AttemptID, reason)
	}
	// Past the write this report cannot move the playhead, so the group is free again
	release()
	if terminal {
		s.releaseStreamAdmission(parsedUserID, fileID)
	} else if !paused {
		s.renewStreamAdmission(parsedUserID, fileID)
	}

	// The listening history credits from the first heartbeat, so it records below the durable line too
	if durable || mediatype.IsMusic(mediaType) {
		s.recordPlayEvent(parsedUserID, fileID, mediaType, req.CurrentTimeSeconds, watched, time.Now().UTC())
	}
	// The history and the insights panel read the end of a session next, so it skips the flush interval
	if terminal {
		_ = s.flushPlayEvents(s.bgCtx())
	}

	switch {
	case !durable && expired:
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": "paused"})
	case !durable:
		c.JSON(http.StatusOK, gin.H{"status": "skipped", "reason": "below_min_resume"})
	case expired:
		c.JSON(http.StatusOK, gin.H{"status": "expired", "reason": "paused", "watched": watched})
	default:
		c.JSON(http.StatusOK, gin.H{"status": "updated", "watched": watched})
	}
}

func (s *Server) isExtraFile(fileID uuid.UUID) bool {
	var extra bool
	return s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM media_extras WHERE id = $1)`, fileID).Scan(&extra) == nil && extra
}

// Extras keep no progress, history or watched state, so they stay out of Continue watching and the statistics, and only the stream slot follows the report
func (s *Server) reportExtraPlayback(c *gin.Context, userID, fileID uuid.UUID, req PlaybackStateRequest) {
	if req.Stopped {
		s.releaseStreamAdmission(userID, fileID)
	} else if !req.Paused {
		s.renewStreamAdmission(userID, fileID)
	}
	c.JSON(http.StatusOK, gin.H{"status": "skipped", "reason": "extra"})
}

type setWatchedRequest struct {
	MediaID      string `json:"media_id" binding:"required"`
	Watched      *bool  `json:"watched" binding:"required"`
	SeasonNumber *int   `json:"season_number"`
	EpisodeID    string `json:"episode_id"`
	MediaFileID  string `json:"media_file_id"`
}

// Backdates watched rows past the active-streams window so a mass-mark shows no live streams, and unwatched deletes the rows
func (s *Server) setPlaybackWatched(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req setWatchedRequest
	if !bindJSON(c, &req) {
		return
	}
	mediaID, err := uuid.Parse(req.MediaID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_id"})
		return
	}
	if !s.mediaKnownToRequest(c, mediaID) {
		return
	}

	var mediaType string
	if err := s.db.QueryRow(`SELECT media_type FROM media WHERE id = $1`, mediaID).Scan(&mediaType); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if mediatype.IsMusic(mediaType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported media type"})
		return
	}
	if (req.SeasonNumber != nil || req.EpisodeID != "") && !mediatype.IsSeries(mediaType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Season/episode scope requires a series"})
		return
	}
	if req.MediaFileID != "" && (mediatype.IsSeries(mediaType) || req.SeasonNumber != nil || req.EpisodeID != "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "media_file_id scope requires a non-series item"})
		return
	}
	var mediaFileID uuid.UUID
	if req.MediaFileID != "" {
		mediaFileID, err = s.parseCurrentFile(c, req.MediaFileID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
			return
		}
	}
	var episodeID uuid.NullUUID
	if req.EpisodeID != "" {
		parsed, err := uuid.Parse(req.EpisodeID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid episode_id"})
			return
		}
		episodeID = uuid.NullUUID{UUID: parsed, Valid: true}
	}

	var rows *sql.Rows
	if mediatype.IsSeries(mediaType) {
		scope, args := "", []any{mediaID}
		if req.SeasonNumber != nil {
			args = append(args, *req.SeasonNumber)
			scope += fmt.Sprintf(` AND ts.season_number = $%d`, len(args))
		}
		if episodeID.Valid {
			args = append(args, episodeID.UUID)
			scope += fmt.Sprintf(` AND te.id = $%d`, len(args))
		}
		const episodes = `
			FROM tv_episodes te
			JOIN tv_seasons ts ON te.season_id = ts.id
			JOIN tv_series tvs ON ts.series_id = tvs.id`
		rows, err = s.db.Query(`
			SELECT te.media_file_id`+episodes+`
			WHERE tvs.media_id = $1 AND te.media_file_id IS NOT NULL`+scope+`
			UNION ALL
			SELECT tp.media_file_id`+episodes+`
			JOIN tv_episode_parts tp ON tp.episode_id = te.id
			WHERE tvs.media_id = $1`+scope, args...)
	} else if req.MediaFileID != "" {
		rows, err = s.db.Query(`SELECT id FROM media_files WHERE media_id = $1 AND id = $2`, mediaID, mediaFileID)
	} else {
		rows, err = s.db.Query(`SELECT id FROM media_files WHERE media_id = $1`, mediaID)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()
	var fileIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			s.logDebug("playback state: skipped a row that failed to scan: %v", err)
			continue
		}
		fileIDs = append(fileIDs, id)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if len(fileIDs) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "No media files"})
		return
	}

	if *req.Watched {
		_, err = s.db.Exec(`
			INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, paused, stopped_at, last_played_at, updated_at)
			SELECT $1, mf.id, COALESCE(mf.duration_seconds, 0), TRUE, FALSE, NOW(), NOW(), NOW() - INTERVAL '`+activeStreamsWindow+`'
			FROM media_files mf
			WHERE mf.id IN `+database.In(2, len(fileIDs))+`
			ON CONFLICT (user_id, media_file_id)
			DO UPDATE SET
				current_time_seconds = EXCLUDED.current_time_seconds,
				watched = TRUE,
				last_played_at = NOW(),`+endedSessionColumns+`
		`, database.Expand([]any{parsedUserID}, fileIDs)...)
	} else {
		_, err = s.db.Exec(`
			DELETE FROM playback_state WHERE user_id = $1 AND media_file_id IN `+database.In(2, len(fileIDs)),
			database.Expand([]any{parsedUserID}, fileIDs)...)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update watched state"})
		return
	}
	// The mass mark rewrites rows the write gate remembers, so its memory of this user goes
	s.playback.forget(parsedUserID)
	c.JSON(http.StatusOK, gin.H{"status": "updated", "files": len(fileIDs)})
}

// Only entries newer than the server's state apply, so a phone syncing late never rolls progress back
func (s *Server) updatePlaybackStateBatch(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Entries []struct {
			MediaFileID        string    `json:"media_file_id" binding:"required"`
			CurrentTimeSeconds float64   `json:"current_time_seconds"`
			Watched            bool      `json:"watched"`
			AttemptID          string    `json:"attempt_id"`
			ClientTimestamp    time.Time `json:"client_timestamp"`
		} `json:"entries" binding:"required"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if len(req.Entries) > 200 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Too many entries (max 200)"})
		return
	}

	rules := s.playbackRules()
	now := time.Now()

	fileIDs := make([]uuid.UUID, 0, len(req.Entries))
	for i := range req.Entries {
		if fileID, err := s.parseCurrentFile(c, req.Entries[i].MediaFileID); err == nil {
			req.Entries[i].MediaFileID = fileID.String()
			fileIDs = append(fileIDs, fileID)
		}
	}
	allowed, err := s.accessibleMediaFiles(c, fileIDs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	// Entries are decided first and written afterwards, so a sync of 200 entries costs one transaction
	type pendingEntry struct {
		fileID    uuid.UUID
		mediaType string
		position  float64
		watched   bool
		at        time.Time
	}
	pending := make([]pendingEntry, 0, len(req.Entries))

	applied, skipped, denied := 0, 0, 0
	for _, entry := range req.Entries {
		fileID, err := uuid.Parse(entry.MediaFileID)
		if err != nil {
			skipped++
			continue
		}
		// Files the caller may not touch must not cost it the rest of the queue
		if !allowed[fileID] {
			denied++
			continue
		}
		// An offline queue can hold reports from a playback that has since been replaced
		if !s.attemptIsCurrent(parsedUserID.String(), fileID.String(), entry.AttemptID) {
			skipped++
			continue
		}
		ts := entry.ClientTimestamp
		if ts.IsZero() || ts.After(now) {
			ts = now
		}

		duration, mediaType := s.fileDurationAndType(fileID)
		watched := entry.Watched
		if duration > 0 {
			watched = computeWatched(entry.CurrentTimeSeconds, duration, rules)
		}
		if !mediatype.IsAudiobook(mediaType) && !shouldSavePlayback(entry.CurrentTimeSeconds, mediaType, rules) && !watched {
			if mediatype.IsMusic(mediaType) {
				s.recordPlayEvent(parsedUserID, fileID, mediaType, entry.CurrentTimeSeconds, watched, ts)
			}
			skipped++
			continue
		}
		pending = append(pending, pendingEntry{fileID, mediaType, entry.CurrentTimeSeconds, watched, ts})
	}

	if len(pending) > 0 {
		tx, err := s.db.Begin()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		defer func() { _ = tx.Rollback() }()

		for _, item := range pending {
			// Offline entries are history by the time they sync, so the row is written already ended
			res, err := tx.Exec(`
				INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, paused, stopped_at, last_played_at, updated_at)
				VALUES ($1, $2, $3, $4, FALSE, NOW(), $5, NOW() - INTERVAL '`+activeStreamsWindow+`')
				ON CONFLICT (user_id, media_file_id)
				DO UPDATE SET
					current_time_seconds = EXCLUDED.current_time_seconds,
					watched = EXCLUDED.watched,
					last_played_at = EXCLUDED.last_played_at,`+endedSessionColumns+`
				WHERE playback_state.last_played_at IS NULL
				   OR playback_state.last_played_at < EXCLUDED.last_played_at
			`, parsedUserID, item.fileID, item.position, item.watched, item.at)
			if err != nil {
				skipped++
				continue
			}
			if n, _ := res.RowsAffected(); n > 0 {
				applied++
				s.recordPlayEvent(parsedUserID, item.fileID, item.mediaType, item.position, item.watched, item.at)
			} else {
				skipped++
			}
		}
		if err := tx.Commit(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		s.playback.forget(parsedUserID)
	}

	c.JSON(http.StatusOK, gin.H{"applied": applied, "skipped": skipped, "denied": denied})
}

func progressPercent(current, duration float64) float64 {
	if duration <= 0 || current <= 0 {
		return 0
	}
	return math.Min(current/duration*100, 100)
}

// Long enough for a series picked up again after a couple of months, short enough that the row falls off on its own
const continueWatchingHorizon = "60 days"

// Music stays out unless its library opts in, and every other library shows until it opts out
func libraryShowsInContinue(libraryType string, advanced map[string]any) bool {
	if show, ok := advanced["show_in_continue"].(bool); ok {
		return show
	}
	return libraryType != "music"
}

func (s *Server) getRecentPlayback(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	limitInt := 20
	if parsed, err := strconv.Atoi(c.DefaultQuery("limit", "20")); err == nil && parsed > 0 && parsed <= 100 {
		limitInt = parsed
	}

	// Grants and kids mode gate Continue watching too, and both predicates reuse the $1 user id
	accessFilter := " AND " + accessPredicate(c, defaultMediaCols, 1)
	args := []any{parsedUserID, limitInt}
	shown, err := s.libraryFlags(libraryShowsInContinue)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	var hidden []any
	for id, show := range shown {
		if !show {
			hidden = append(hidden, id)
		}
	}
	if len(hidden) > 0 {
		accessFilter += " AND (m.library_id IS NULL OR m.library_id NOT IN " + database.In(3, len(hidden)) + ")"
		args = append(args, hidden...)
	}

	// Correlated scalar subqueries cost one index probe per row on both engines, which LATERAL gives Postgres alone
	seriesDone := "ranked.watched = TRUE AND ranked.media_type IN " + mediatype.SeriesSQL
	nextEpisodeScalar := `COALESCE((` + nextEpisodePartSQL("ranked.media_file_id", "$1", seriesDone) + `), (` +
		nextUnwatchedFileSQL("ranked.newest_first", "ranked.media_id", "ranked.media_file_id", "$1", seriesDone) + `))`
	nextTrackScalar := `
			SELECT mf3.id
			FROM media_files mf3
			LEFT JOIN playback_state ps3 ON ps3.media_file_id = mf3.id AND ps3.user_id = $1
			WHERE ranked.watched = TRUE
			  AND ranked.media_type = 'audiobook'
			  AND mf3.media_id = ranked.media_id
			  AND mf3.missing_since IS NULL
			  AND ` + mediatype.PartOrderTuple("mf3") + ` > ` + mediatype.PartOrderTuple("ranked") + `
			  AND COALESCE(ps3.watched, FALSE) = FALSE
			ORDER BY ` + mediatype.PartOrderBy("mf3") + `
			LIMIT 1`
	nextPartScalar := `
			SELECT mf4.id
			FROM media_files mf4
			LEFT JOIN playback_state ps4 ON ps4.media_file_id = mf4.id AND ps4.user_id = $1
			WHERE ranked.watched = TRUE
			  AND ranked.media_type IN ` + mediatype.FilmSQL + `
			  AND mf4.media_id = ranked.media_id
			  AND mf4.missing_since IS NULL
			  AND ` + mediatype.PartOrderTuple("mf4") + ` > ` + mediatype.PartOrderTuple("ranked") + `
			  AND COALESCE(ps4.watched, FALSE) = FALSE
			ORDER BY ` + mediatype.PartOrderBy("mf4") + `
			LIMIT 1`
	horizon := "NOW() - INTERVAL '" + continueWatchingHorizon + "'"
	// Seconds between a series and its newest episode. Everything arrives at once on a new server, and none of that is news
	grownLater := database.SQLDialect().EpochDiff("(SELECT MAX(gte.created_at) FROM tv_episodes gte WHERE gte.season_id = ts.id)", "gm.created_at")
	// Set only when the next episode did not exist yet at the last play. An imported history is recorded after its episodes, so it brings nothing back
	arrivedSQL := `CASE WHEN NOT ranked.newest_first AND ranked.media_id IN (SELECT media_id FROM grown) THEN (
				SELECT MAX(te.created_at)
				FROM tv_episodes te
				WHERE te.media_file_id = (` + nextEpisodeScalar + `)
				  AND te.created_at > ranked.last_played_at
				  AND te.created_at > ranked.recorded_at
				  AND te.created_at > ` + horizon + `
			) END`
	episodeScalar := func(col string) string {
		return `(SELECT ` + col + `
			FROM tv_episodes te
			JOIN tv_seasons ts ON te.season_id = ts.id
			WHERE cur.media_type IN ` + mediatype.SeriesSQL + `
			  AND ` + episodeOfFileSQL("CASE WHEN cur.watched THEN cur.next_ep_file_id ELSE cur.media_file_id END") + `
			ORDER BY ts.season_number, te.episode_number
			LIMIT 1)`
	}
	partsScalar := func(agg string) string {
		return `(SELECT ` + agg + `
			FROM media_files mf5
			LEFT JOIN playback_state ps5 ON ps5.media_file_id = mf5.id AND ps5.user_id = $1
			WHERE cur.media_type IN ` + mediatype.FilmSQL + `
			  AND mf5.media_id = cur.media_id)`
	}

	rows, err := s.db.Query(`
		WITH grown AS MATERIALIZED (
			SELECT DISTINCT tvs.media_id
			FROM tv_seasons ts
			JOIN tv_series tvs ON tvs.id = ts.series_id
			JOIN media gm ON gm.id = tvs.media_id
			WHERE ts.id IN (SELECT te.season_id FROM tv_episodes te WHERE te.created_at > `+horizon+`)
			  AND `+grownLater+` > 86400
		), plays AS (
			SELECT ps.* FROM playback_state ps
			WHERE ps.user_id = $1 AND ps.last_played_at > `+horizon+`
			UNION ALL
			SELECT ps.*
			FROM grown
			JOIN playback_state ps ON ps.id = (
				SELECT gps.id
				FROM media_files mf
				JOIN playback_state gps ON gps.media_file_id = mf.id AND gps.user_id = $1
				WHERE mf.media_id = grown.media_id
				  AND mf.missing_since IS NULL
				  AND gps.last_played_at IS NOT NULL
				  AND `+hasEpisodeSQL+`
				ORDER BY gps.last_played_at DESC
				LIMIT 1
			)
			WHERE ps.watched AND ps.last_played_at <= `+horizon+`
		), ranked AS (
			SELECT
				ps.media_file_id,
				`+s.resumePositionExpr("ps", "m", "mf")+` AS current_time_seconds,
				ps.watched,
				ps.last_played_at,
				ps.created_at AS recorded_at,
				mf.media_id,
				mf.duration_seconds,
				mf.disc_number,
				mf.track_number,
				mf.file_path,
				m.title,
				m.poster_url,
				m.backdrop_url,
				m.media_type,
				m.library_id,
				`+squarePosterSQL+` AS square_poster,
				`+newestFirstSQL+` AS newest_first,
				row_number() OVER (PARTITION BY mf.media_id ORDER BY ps.last_played_at DESC) AS rn
			FROM plays ps
			JOIN media_files mf ON ps.media_file_id = mf.id
			JOIN media m ON mf.media_id = m.id
			WHERE mf.missing_since IS NULL
				AND (m.media_type NOT IN `+mediatype.SeriesSQL+` OR `+hasEpisodeSQL+`)
				AND (
					(m.media_type = 'music' AND `+s.resumePositionExpr("ps", "m", "mf")+` > 0) OR
					(m.media_type <> 'music' AND ps.watched = false) OR
					((m.media_type IN `+mediatype.SeriesSQL+` OR m.media_type = 'audiobook') AND ps.watched = true) OR
					(m.media_type IN `+mediatype.FilmSQL+` AND ps.watched = true AND EXISTS (
						SELECT 1
						FROM media_files mfp
						LEFT JOIN playback_state psp ON psp.media_file_id = mfp.id AND psp.user_id = $1
						WHERE mfp.media_id = mf.media_id
						  AND `+mediatype.PartOrderTuple("mfp")+` > `+mediatype.PartOrderTuple("mf")+`
						  AND COALESCE(psp.watched, false) = false
					))
				)`+accessFilter+`
		), arrivals AS MATERIALIZED (
			SELECT ranked.*, `+arrivedSQL+` AS arrived_at
			FROM ranked
			WHERE ranked.rn = 1
			  AND NOT EXISTS (
				SELECT 1 FROM continue_hidden ch
				WHERE ch.user_id = $1 AND ch.media_id = ranked.media_id AND ch.hidden_at >= ranked.last_played_at
			  )
		), cur AS (
			SELECT ranked.*,
				COALESCE(ranked.arrived_at, ranked.last_played_at) AS row_date,
				(`+nextEpisodeScalar+`) AS next_ep_file_id,
				(`+nextTrackScalar+`) AS next_tr_file_id,
				(`+nextPartScalar+`) AS next_part_file_id
			FROM arrivals ranked
			WHERE ranked.arrived_at IS NOT NULL OR ranked.last_played_at > `+horizon+`
			ORDER BY COALESCE(ranked.arrived_at, ranked.last_played_at) DESC
			LIMIT $2
		)
		SELECT
			cur.media_file_id,
			cur.current_time_seconds,
			cur.watched,
			cur.last_played_at,
			cur.media_id,
			cur.duration_seconds,
			cur.title,
			cur.poster_url,
			cur.backdrop_url,
			cur.media_type,
			cur.library_id,
			cur.square_poster,
			CAST(cur.next_ep_file_id AS TEXT),
			nef.duration_seconds,
			CAST(ntf.id AS TEXT),
			`+s.resumePositionExpr("ntps", "cur", "ntf")+`,
			ntps.watched,
			ntf.duration_seconds,
			`+episodeScalar("ts.season_number")+`,
			`+episodeScalar("te.episode_number")+`,
			`+episodeScalar("te.title")+`,
			CAST(npf.id AS TEXT),
			`+s.resumePositionExpr("npps", "cur", "npf")+`,
			npf.duration_seconds,
			`+partsScalar("COUNT(*)")+`,
			`+partsScalar("COALESCE(SUM(COALESCE(mf5.duration_seconds, 0)), 0)")+`,
			`+partsScalar(`COALESCE(SUM(CASE
			           WHEN COALESCE(ps5.watched, FALSE) THEN COALESCE(mf5.duration_seconds, 0)
			           ELSE COALESCE(`+s.resumePositionExpr("ps5", "cur", "mf5")+`, 0)
			       END), 0)`)+`
		FROM cur
		LEFT JOIN media_files nef ON nef.id = cur.next_ep_file_id
		LEFT JOIN media_files ntf ON ntf.id = cur.next_tr_file_id
		LEFT JOIN playback_state ntps ON ntps.media_file_id = cur.next_tr_file_id AND ntps.user_id = $1
		LEFT JOIN media_files npf ON npf.id = cur.next_part_file_id
		LEFT JOIN playback_state npps ON npps.media_file_id = cur.next_part_file_id AND npps.user_id = $1
		ORDER BY cur.row_date DESC
	`, args...)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	type RecentItem struct {
		MediaFileID        string    `json:"media_file_id"`
		CurrentTimeSeconds float64   `json:"current_time_seconds"`
		DurationSeconds    *float64  `json:"duration_seconds,omitempty"`
		ProgressPercent    float64   `json:"progress_percent"`
		Watched            bool      `json:"watched"`
		LastPlayedAt       time.Time `json:"last_played_at"`
		MediaID            string    `json:"media_id"`
		Title              string    `json:"title"`
		PosterURL          *string   `json:"poster_url"`
		BackdropURL        *string   `json:"backdrop_url,omitempty"`
		MediaType          string    `json:"media_type"`
		LibraryID          *string   `json:"library_id,omitempty"`
		SquarePoster       bool      `json:"square_poster,omitempty"`
		SeasonNumber       *int      `json:"season_number,omitempty"`
		EpisodeNumber      *int      `json:"episode_number,omitempty"`
		EpisodeTitle       *string   `json:"episode_title,omitempty"`
	}

	var items []RecentItem

	for rows.Next() {
		var item RecentItem
		var posterURL, backdropURL sql.NullString
		var duration sql.NullInt32
		var libraryID uuid.NullUUID
		var nextEpFileID sql.NullString
		var nextEpDur sql.NullInt32
		var nextTrackID sql.NullString
		var nextTrackTime sql.NullFloat64
		var nextTrackWatched sql.NullBool
		var nextTrackDur sql.NullInt32
		var seasonNum, episodeNum sql.NullInt32
		var epTitle sql.NullString
		var nextPartID sql.NullString
		var nextPartTime sql.NullFloat64
		var nextPartDur sql.NullInt32
		var partCount int
		var partsTotal, partsElapsed sql.NullFloat64
		err := rows.Scan(
			&item.MediaFileID,
			&item.CurrentTimeSeconds,
			&item.Watched,
			&item.LastPlayedAt,
			&item.MediaID,
			&duration,
			&item.Title,
			&posterURL,
			&backdropURL,
			&item.MediaType,
			&libraryID,
			&item.SquarePoster,
			&nextEpFileID,
			&nextEpDur,
			&nextTrackID,
			&nextTrackTime,
			&nextTrackWatched,
			&nextTrackDur,
			&seasonNum,
			&episodeNum,
			&epTitle,
			&nextPartID,
			&nextPartTime,
			&nextPartDur,
			&partCount,
			&partsTotal,
			&partsElapsed,
		)
		if err != nil {
			s.logDebug("continue watching: skipped a row that failed to scan: %v", err)
			continue
		}
		if posterURL.Valid {
			item.PosterURL = &posterURL.String
		}
		if backdropURL.Valid && backdropURL.String != "" {
			item.BackdropURL = &backdropURL.String
		}
		if libraryID.Valid {
			lib := libraryID.UUID.String()
			item.LibraryID = &lib
		}
		var dur float64
		if duration.Valid && duration.Int32 > 0 {
			dur = float64(duration.Int32)
			item.DurationSeconds = &dur
		}
		item.ProgressPercent = progressPercent(item.CurrentTimeSeconds, dur)

		// Finished entries continue with the next unwatched episode or track, or drop out
		if mediatype.IsSeries(item.MediaType) && item.Watched {
			if !nextEpFileID.Valid {
				continue
			}
			item.MediaFileID = nextEpFileID.String
			item.CurrentTimeSeconds = 0
			item.Watched = false
			item.ProgressPercent = 0
			if nextEpDur.Valid && nextEpDur.Int32 > 0 {
				d := float64(nextEpDur.Int32)
				item.DurationSeconds = &d
			}
		}

		if mediatype.IsAudiobook(item.MediaType) && item.Watched {
			if !nextTrackID.Valid {
				continue
			}
			item.MediaFileID = nextTrackID.String
			item.CurrentTimeSeconds = 0
			if nextTrackTime.Valid {
				item.CurrentTimeSeconds = nextTrackTime.Float64
			}
			item.Watched = nextTrackWatched.Valid && nextTrackWatched.Bool
			var nextDuration float64
			item.DurationSeconds = nil
			if nextTrackDur.Valid && nextTrackDur.Int32 > 0 {
				nextDuration = float64(nextTrackDur.Int32)
				item.DurationSeconds = &nextDuration
			}
			item.ProgressPercent = progressPercent(item.CurrentTimeSeconds, nextDuration)
		}

		// Multi-part films report the combined runtime while the file id still addresses the part to resume
		if mediatype.IsFilm(item.MediaType) && item.Watched {
			if !nextPartID.Valid {
				continue
			}
			item.MediaFileID = nextPartID.String
			item.CurrentTimeSeconds = 0
			if nextPartTime.Valid {
				item.CurrentTimeSeconds = nextPartTime.Float64
			}
			item.Watched = false
			item.DurationSeconds = nil
			if nextPartDur.Valid && nextPartDur.Int32 > 0 {
				d := float64(nextPartDur.Int32)
				item.DurationSeconds = &d
			}
		}
		if mediatype.IsFilm(item.MediaType) && partCount > 1 && partsTotal.Float64 > 0 {
			total := partsTotal.Float64
			item.DurationSeconds = &total
			item.ProgressPercent = progressPercent(partsElapsed.Float64, total)
		}

		if mediatype.IsSeries(item.MediaType) && seasonNum.Valid && episodeNum.Valid {
			sn := int(seasonNum.Int32)
			en := int(episodeNum.Int32)
			item.SeasonNumber = &sn
			item.EpisodeNumber = &en
			if epTitle.Valid && epTitle.String != "" {
				item.EpisodeTitle = &epTitle.String
			}
		}

		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	c.JSON(http.StatusOK, items)
}

// The progress stays, so the title page still resumes, and the next durable report brings the entry back
func (s *Server) hideFromContinue(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	mediaID, err := uuid.Parse(c.Param("media_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaKnownToRequest(c, mediaID) {
		return
	}
	if _, err := s.db.Exec(`
		INSERT INTO continue_hidden (user_id, media_id, hidden_at) VALUES ($1, $2, NOW())
		ON CONFLICT (user_id, media_id) DO UPDATE SET hidden_at = EXCLUDED.hidden_at
	`, userID, mediaID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update Continue watching"})
		return
	}
	c.Status(http.StatusNoContent)
}

type PlaybackSummaryItem struct {
	MediaID         string  `json:"media_id"`
	Watched         bool    `json:"watched"`
	InProgress      bool    `json:"in_progress"`
	ProgressPercent float64 `json:"progress_percent"`
	CurrentFileID   *string `json:"current_file_id,omitempty"`
}

type playbackSummaryRequest struct {
	MediaIDs []string `json:"media_ids"`
}

func (s *Server) postPlaybackSummary(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var body playbackSummaryRequest
	if !bindJSON(c, &body) {
		return
	}
	s.respondPlaybackSummary(c, parsedUserID, parseUUIDs(body.MediaIDs))
}

// Ids that are not uuids are dropped rather than refused, so one bad entry never costs the rest of the list
func (s *Server) respondPlaybackSummary(c *gin.Context, userID uuid.UUID, mediaIDs []uuid.UUID) {
	if len(mediaIDs) == 0 {
		c.JSON(http.StatusOK, []PlaybackSummaryItem{})
		return
	}
	summaries, err := s.playbackSummaryForIDs(c, userID, mediaIDs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, summaries)
}

type summaryFileRow struct {
	fileID      uuid.UUID
	currentTime float64
	watched     bool
	duration    float64
	hasState    bool
}

// Measures the position reached across the parts or chapters against their combined runtime. Fully watched titles are the shared rollup's case
func applyCombinedProgress(item *PlaybackSummaryItem, files []summaryFileRow) {
	var elapsed, total float64
	for _, fr := range files {
		total += fr.duration
		if fr.watched {
			elapsed += fr.duration
		} else {
			elapsed += fr.currentTime
		}
	}
	if elapsed <= 0 {
		return
	}
	item.InProgress = true
	item.ProgressPercent = progressPercent(elapsed, total)
	if item.CurrentFileID != nil {
		return
	}
	// Nothing is mid-part, so the title continues at the first part not finished yet
	for _, fr := range files {
		if !fr.watched {
			fid := fr.fileID.String()
			item.CurrentFileID = &fid
			return
		}
	}
}

func (s *Server) playbackSummaryForIDs(c *gin.Context, parsedUserID uuid.UUID, mediaIDs []uuid.UUID) ([]PlaybackSummaryItem, error) {
	// An item the caller already named stays answerable, so a detail page of missing files keeps its resume state
	accessFilter := " AND " + accessPredicate(c, collectionMediaCols, 1)
	// Most recently played first, so the aggregation sees the last touched file before the rest
	rows, err := s.db.Query(`
		SELECT m.id, m.media_type, mf.id, `+s.resumePositionExpr("ps", "m", "mf")+`, ps.watched, mf.duration_seconds, ps.last_played_at,
		       COALESCE(mf.disc_number, 1), COALESCE(mf.track_number, 9999), mf.file_path
		FROM media m
		JOIN media_files mf ON mf.media_id = m.id
		LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
		WHERE m.id IN `+database.In(2, len(mediaIDs))+` AND m.media_type NOT IN `+mediatype.SeriesSQL+accessFilter+`
		ORDER BY 1, 7 DESC NULLS LAST, 8, 9, 10
	`, database.Expand([]any{parsedUserID}, mediaIDs)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byMedia := map[string][]summaryFileRow{}
	mediaTypes := map[string]string{}

	for rows.Next() {
		var mediaID, fileID uuid.UUID
		var mediaType string
		var currentTime sql.NullFloat64
		var watched sql.NullBool
		var duration sql.NullInt32
		var lastPlayed sql.NullTime
		var disc, track sql.NullInt32
		var path string
		if err := rows.Scan(&mediaID, &mediaType, &fileID, &currentTime, &watched, &duration, &lastPlayed, &disc, &track, &path); err != nil {
			s.logDebug("playback recent: skipped a row that failed to scan: %v", err)
			continue
		}
		key := mediaID.String()
		mediaTypes[key] = mediaType
		fr := summaryFileRow{fileID: fileID}
		if duration.Valid && duration.Int32 > 0 {
			fr.duration = float64(duration.Int32)
		}
		if currentTime.Valid {
			fr.currentTime = currentTime.Float64
			fr.hasState = true
		}
		if watched.Valid {
			fr.watched = watched.Bool
			fr.hasState = true
		}
		byMedia[key] = append(byMedia[key], fr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	episodes, err := s.seriesEpisodeCounts(c, parsedUserID, mediaIDs)
	if err != nil {
		return nil, err
	}
	var seriesIDs []uuid.UUID
	for _, mid := range mediaIDs {
		if _, ok := episodes[mid.String()]; ok {
			seriesIDs = append(seriesIDs, mid)
		}
	}
	continues, err := s.seriesContinueEpisodes(c, parsedUserID, seriesIDs)
	if err != nil {
		return nil, err
	}

	var summaries []PlaybackSummaryItem
	for _, mid := range mediaIDs {
		key := mid.String()
		if count, ok := episodes[key]; ok {
			item := PlaybackSummaryItem{MediaID: key}
			if count.watched == count.total {
				item.Watched = true
				item.ProgressPercent = 100
			} else {
				continues[key].apply(&item)
			}
			summaries = append(summaries, item)
			continue
		}
		files := byMedia[key]
		if len(files) == 0 {
			summaries = append(summaries, PlaybackSummaryItem{MediaID: key})
			continue
		}

		item := PlaybackSummaryItem{MediaID: key}
		mediaType := mediaTypes[key]

		allWatched := true
		var bestInProgress *summaryFileRow
		watchedCount := 0
		for i := range files {
			fr := &files[i]
			if !fr.hasState || !fr.watched {
				allWatched = false
			}
			if fr.watched {
				watchedCount++
			}
			if fr.hasState && !fr.watched && fr.currentTime > 0 {
				if bestInProgress == nil || fr.currentTime > bestInProgress.currentTime {
					bestInProgress = fr
				}
			}
		}

		switch {
		case allWatched && len(files) > 0 && watchedCount > 0:
			item.Watched = true
			item.ProgressPercent = 100
		case bestInProgress != nil:
			item.InProgress = true
			fid := bestInProgress.fileID.String()
			item.CurrentFileID = &fid
			item.ProgressPercent = progressPercent(bestInProgress.currentTime, bestInProgress.duration)
		}
		if !item.Watched && (mediatype.IsFilm(mediaType) && len(files) > 1 || mediatype.IsAudiobook(mediaType)) {
			applyCombinedProgress(&item, files)
		}
		summaries = append(summaries, item)
	}

	return summaries, nil
}

type episodeCount struct {
	total, watched int
}

// Counted in the database, since a page of long series has thousands of episodes. Series without a playable episode are left out
func (s *Server) seriesEpisodeCounts(c *gin.Context, userID uuid.UUID, mediaIDs []uuid.UUID) (map[string]episodeCount, error) {
	rows, err := s.db.Query(`
		SELECT m.id, COUNT(*), SUM(CASE WHEN ps.watched = TRUE THEN 1 ELSE 0 END)
		FROM media m
		JOIN tv_series tvs ON tvs.media_id = m.id
		JOIN tv_seasons ts ON ts.series_id = tvs.id
		JOIN tv_episodes te ON te.season_id = ts.id
		LEFT JOIN playback_state ps ON ps.media_file_id = te.media_file_id AND ps.user_id = $1
		WHERE m.id IN `+database.In(2, len(mediaIDs))+` AND m.media_type IN `+mediatype.SeriesSQL+` AND te.media_file_id IS NOT NULL
		  AND `+accessPredicate(c, collectionMediaCols, 1)+`
		GROUP BY m.id
	`, database.Expand([]any{userID}, mediaIDs)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]episodeCount{}
	for rows.Next() {
		var mediaID uuid.UUID
		var count episodeCount
		if err := rows.Scan(&mediaID, &count.total, &count.watched); err != nil {
			return nil, err
		}
		counts[mediaID.String()] = count
	}
	return counts, rows.Err()
}

// Where Continue watching picks a series up. Fields stay empty for a series nobody has played
type seriesContinue struct {
	fileID   string
	position float64
	duration sql.NullInt32
	watched  bool
	next     sql.NullString
}

// Finished anchors hand over at the start of the next episode, which is not in progress yet
func (sc seriesContinue) apply(item *PlaybackSummaryItem) {
	switch {
	case sc.fileID == "":
	case !sc.watched:
		item.CurrentFileID = &sc.fileID
		item.InProgress = sc.position > 0
		if sc.duration.Valid {
			item.ProgressPercent = progressPercent(sc.position, float64(sc.duration.Int32))
		}
	case sc.next.Valid:
		item.CurrentFileID = &sc.next.String
	}
}

// The anchor of seriesAnchorEpisode and the handover of nextUnwatchedEpisodeSQL, batched for a page of posters
func (s *Server) seriesContinueEpisodes(c *gin.Context, userID uuid.UUID, mediaIDs []uuid.UUID) (map[string]seriesContinue, error) {
	found := map[string]seriesContinue{}
	if len(mediaIDs) == 0 {
		return found, nil
	}
	next := `COALESCE((` + nextEpisodePartSQL("anchored.media_file_id", "$1", "anchored.watched = TRUE") + `), (` +
		nextUnwatchedFileSQL("anchored.newest_first", "anchored.media_id", "anchored.media_file_id", "$1", "anchored.watched = TRUE") + `))`
	// Materialized with a left join, or the planner starts from every state of the account instead of the files of the named series
	rows, err := s.db.Query(`
		WITH files AS MATERIALIZED (
			SELECT m.id AS media_id, mf.id, ps.watched, mf.duration_seconds, ps.last_played_at,
			       `+newestFirstSQL+` AS newest_first,
			       COALESCE(`+s.resumePositionExpr("ps", "m", "mf")+`, 0) AS position
			FROM media m
			JOIN media_files mf ON mf.media_id = m.id
			LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
			WHERE m.id IN `+database.In(2, len(mediaIDs))+`
			  AND mf.missing_since IS NULL
			  AND `+accessPredicate(c, collectionMediaCols, 1)+`
		), anchored AS (
			SELECT mf.media_id, mf.id AS media_file_id, mf.watched, mf.duration_seconds, mf.last_played_at, mf.newest_first, mf.position,
			       row_number() OVER (PARTITION BY mf.media_id ORDER BY mf.last_played_at DESC, ts.season_number, te.episode_number) AS rn
			FROM files mf`+episodeOfFileJoin+`
			WHERE mf.last_played_at IS NOT NULL
		)
		SELECT anchored.media_id, CAST(anchored.media_file_id AS TEXT), anchored.position, anchored.watched,
		       anchored.duration_seconds, CAST((`+next+`) AS TEXT)
		FROM anchored
		WHERE anchored.rn = 1
	`, database.Expand([]any{userID}, mediaIDs)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var mediaID uuid.UUID
		var sc seriesContinue
		if err := rows.Scan(&mediaID, &sc.fileID, &sc.position, &sc.watched, &sc.duration, &sc.next); err != nil {
			return nil, err
		}
		found[mediaID.String()] = sc
	}
	return found, rows.Err()
}

func (s *Server) getMediaPlaybackState(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	mediaID := c.Param("id")
	parsedMediaID, err := uuid.Parse(mediaID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}

	if !s.mediaKnownToRequest(c, parsedMediaID) {
		return
	}

	var mediaType string
	if err := s.db.QueryRow(`SELECT media_type FROM media WHERE id = $1`, parsedMediaID).Scan(&mediaType); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}

	type FileState struct {
		MediaFileID        string     `json:"media_file_id"`
		CurrentTimeSeconds *float64   `json:"current_time_seconds,omitempty"`
		DurationSeconds    *float64   `json:"duration_seconds,omitempty"`
		ProgressPercent    float64    `json:"progress_percent"`
		Watched            bool       `json:"watched"`
		LastPlayedAt       *time.Time `json:"last_played_at,omitempty"`
	}

	files, err := s.mediaFileStates(parsedUserID, parsedMediaID, mediaType)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	var states []FileState
	for _, file := range files {
		state := FileState{
			MediaFileID: file.fileID.String(),
			Watched:     file.watched.Valid && file.watched.Bool,
		}
		var dur float64
		if file.duration.Valid && file.duration.Int32 > 0 {
			dur = float64(file.duration.Int32)
			state.DurationSeconds = &dur
		}
		if file.currentTime.Valid {
			value := file.currentTime.Float64
			state.CurrentTimeSeconds = &value
			state.ProgressPercent = progressPercent(value, dur)
		}
		if file.lastPlayedAt.Valid {
			state.LastPlayedAt = &file.lastPlayedAt.Time
		}
		states = append(states, state)
	}

	c.JSON(http.StatusOK, states)
}

type mediaFileState struct {
	fileID       uuid.UUID
	currentTime  sql.NullFloat64
	watched      sql.NullBool
	lastPlayedAt sql.NullTime
	duration     sql.NullInt32
	missing      bool
}

// Unstarted files keep NULL columns, which tells "never played" from "at the very start". Callers check access
func (s *Server) mediaFileStates(userID, mediaID uuid.UUID, mediaType string) ([]mediaFileState, error) {
	var rows *sql.Rows
	var err error
	if mediatype.IsSeries(mediaType) {
		rows, err = s.db.Query(`
			SELECT te.media_file_id, `+s.resumePositionExpr("ps", "m", "mf")+`,
			       CASE WHEN ps.watched = TRUE AND EXISTS (`+nextEpisodePartSQL("te.media_file_id", "$1", "TRUE")+`) THEN FALSE ELSE ps.watched END,
			       ps.last_played_at, mf.duration_seconds,
			       mf.missing_since IS NOT NULL
			FROM tv_episodes te
			JOIN tv_seasons ts ON te.season_id = ts.id
			JOIN tv_series tvs ON ts.series_id = tvs.id
			JOIN media m ON m.id = tvs.media_id
			LEFT JOIN media_files mf ON mf.id = te.media_file_id
			LEFT JOIN playback_state ps ON ps.media_file_id = te.media_file_id AND ps.user_id = $1
			WHERE tvs.media_id = $2 AND te.media_file_id IS NOT NULL
			ORDER BY ts.season_number, te.episode_number
		`, userID, mediaID)
	} else {
		rows, err = s.db.Query(`
			SELECT mf.id, `+s.resumePositionExpr("ps", "m", "mf")+`, ps.watched, ps.last_played_at, mf.duration_seconds,
			       mf.missing_since IS NOT NULL
			FROM media_files mf
			JOIN media m ON m.id = mf.media_id
			LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
			WHERE mf.media_id = $2
			ORDER BY `+mediatype.PartOrderBy("mf")+`
		`, userID, mediaID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var files []mediaFileState
	for rows.Next() {
		var file mediaFileState
		if err := rows.Scan(&file.fileID, &file.currentTime, &file.watched, &file.lastPlayedAt, &file.duration, &file.missing); err != nil {
			s.logDebug("playback state: skipped a row that failed to scan: %v", err)
			continue
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

// The first unfinished file in play order and its stored seconds, or the start of a book whose files are all finished
func (s *Server) audiobookResume(userID, mediaID uuid.UUID) (int, float64) {
	files, err := s.mediaFileStates(userID, mediaID, "audiobook")
	if err != nil {
		return 0, 0
	}
	for i, file := range files {
		if file.missing || (file.watched.Valid && file.watched.Bool) {
			continue
		}
		if file.currentTime.Valid {
			return i, file.currentTime.Float64
		}
		return i, 0
	}
	return 0, 0
}

func (s *Server) getMediaFileTracks(c *gin.Context) {
	mediaFileID := c.Param("id")
	fileID, err := uuid.Parse(mediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}

	if !s.requestCanPlayMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	audioTracks, subtitleTracks := s.loadMediaTracks(fileID)
	// Extras and unprobed files have no track rows, and the clients read a list either way
	if audioTracks == nil {
		audioTracks = []models.MediaAudioTrack{}
	}
	if subtitleTracks == nil {
		subtitleTracks = []models.MediaSubtitleTrack{}
	}

	// The default tracks are decided here rather than in each client, so the clients cannot drift apart
	userID, _ := s.currentUserID(c)
	trackCtx := s.trackContextFor(userID, fileID)
	defaults := resolveTracks(trackCtx.prefs, trackCtx.memory, audioTracks, subtitleTracks, trackCtx.originalLanguage)

	c.JSON(http.StatusOK, gin.H{
		"audio_tracks":    audioTracks,
		"subtitle_tracks": subtitleTracks,
		"defaults":        defaults,
		// Empty for a film. The clients write a manual track choice against it
		"series_media_id": trackCtx.seriesMediaID,
		"chapters":        s.fileChapters(c.Request.Context(), fileID),
		// The offset a client applies to its own cues, which a download keeps with the rest of this answer
		"subtitle_offset_ms": s.subtitleOffset(userID, fileID),
	})
}

// Read from the probe cache the stream session shares, so a player that loads its tracks first costs one ffprobe at most
func (s *Server) fileChapters(ctx context.Context, fileID uuid.UUID) []transcode.Chapter {
	none := []transcode.Chapter{}
	path, err := s.openableMediaFile(ctx, fileID)
	if err != nil || !mediatype.IsVideoFile(path) {
		return none
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, path)
	if err != nil {
		return none
	}
	if shown := transcode.ShownChapters(info.Chapters); len(shown) > 0 {
		return shown
	}
	return none
}
