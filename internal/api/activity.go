// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Activity endpoints for streaming bandwidth accounting, now-playing, GPU and server statistics

package api

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

const bandwidthRingMinutes = 24 * 60

type bandwidthRecorder struct {
	mu    sync.Mutex
	bytes [bandwidthRingMinutes]int64
	stamp [bandwidthRingMinutes]int64
}

func (r *bandwidthRecorder) Add(n int64) {
	if n <= 0 {
		return
	}
	minute := time.Now().Unix() / 60
	idx := minute % bandwidthRingMinutes
	r.mu.Lock()
	if r.stamp[idx] != minute {
		r.stamp[idx] = minute
		r.bytes[idx] = 0
	}
	r.bytes[idx] += n
	r.mu.Unlock()
}

// One minute of traffic, t in Unix seconds at the start of the minute
type bandwidthPoint struct {
	Timestamp int64 `json:"t"`
	Bytes     int64 `json:"bytes"`
}

// One bucket per minute, oldest first
func (r *bandwidthRecorder) Series(minutes int) []bandwidthPoint {
	if minutes <= 0 || minutes > bandwidthRingMinutes {
		minutes = 60
	}
	now := time.Now().Unix() / 60
	out := make([]bandwidthPoint, 0, minutes)
	r.mu.Lock()
	for m := now - int64(minutes) + 1; m <= now; m++ {
		idx := m % bandwidthRingMinutes
		var b int64
		if r.stamp[idx] == m {
			b = r.bytes[idx]
		}
		out = append(out, bandwidthPoint{Timestamp: m * 60, Bytes: b})
	}
	r.mu.Unlock()
	return out
}

func (r *bandwidthRecorder) restore(minute, bytes int64) {
	idx := minute % bandwidthRingMinutes
	r.mu.Lock()
	if r.stamp[idx] != minute {
		r.stamp[idx] = minute
		r.bytes[idx] = bytes
	}
	r.mu.Unlock()
}

func (s *Server) startBandwidthPersistence() {
	cutoff := time.Now().Unix()/60 - bandwidthRingMinutes
	if rows, err := s.db.QueryContext(s.bgCtx(), `SELECT minute, bytes FROM bandwidth_samples WHERE minute > $1`, cutoff); err == nil {
		for rows.Next() {
			var minute, bytes int64
			if err := rows.Scan(&minute, &bytes); err != nil {
				s.logDebug("bandwidth history: skipped a row that failed to scan: %v", err)
				continue
			}
			s.bandwidth.restore(minute, bytes)
		}
		rows.Close()
		_ = rows.Err()
	}

	s.startPeriodicWorker(time.Minute, time.Minute, func() { _ = s.flushBandwidth(s.bgCtx()) })
}

func (s *Server) flushBandwidth(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, p := range s.bandwidth.Series(3) {
		if p.Bytes == 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO bandwidth_samples (minute, bytes) VALUES ($1, $2)
			ON CONFLICT (minute) DO UPDATE SET bytes = EXCLUDED.bytes
		`, p.Timestamp/60, p.Bytes); err != nil {
			return err
		}
	}
	return nil
}

type countingResponseWriter struct {
	gin.ResponseWriter
	written *int64
}

func (w *countingResponseWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	atomic.AddInt64(w.written, int64(n))
	return n, err
}

func (w *countingResponseWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	atomic.AddInt64(w.written, int64(n))
	return n, err
}

func (s *Server) trackBandwidth(c *gin.Context) {
	var written int64
	c.Writer = &countingResponseWriter{ResponseWriter: c.Writer, written: &written}
	c.Next()
	s.bandwidth.Add(atomic.LoadInt64(&written))
}

func (s *Server) collectBandwidth(minutes int) gin.H {
	return gin.H{"points": s.bandwidth.Series(minutes)}
}

const transcoderSessionWindow = 2 * time.Minute

type nowPlayingEntry struct {
	UserID          string    `json:"user_id"`
	Username        string    `json:"username"`
	FirstName       string    `json:"first_name"`
	AvatarURL       *string   `json:"avatar_url"`
	MediaID         string    `json:"media_id"`
	MediaFileID     string    `json:"media_file_id"`
	Title           string    `json:"title"`
	FileTitle       string    `json:"file_title"`
	SeasonNumber    *int      `json:"season_number,omitempty"`
	EpisodeNumber   *int      `json:"episode_number,omitempty"`
	EpisodeTitle    *string   `json:"episode_title,omitempty"`
	MediaType       string    `json:"media_type"`
	PosterURL       string    `json:"poster_url,omitempty"`
	SquarePoster    bool      `json:"square_poster,omitempty"`
	DurationSeconds int       `json:"duration_seconds"`
	PositionSeconds float64   `json:"position_seconds"`
	UpdatedAt       time.Time `json:"updated_at"`
	Paused          bool      `json:"paused"`
	Device          string    `json:"device"`
	DeviceDetail    string    `json:"device_detail,omitempty"`
	DeviceForm      string    `json:"device_form,omitempty"`
	DeviceID        string    `json:"device_id,omitempty"`

	Stream *streamMode `json:"stream,omitempty"`
}

// Shares activePlaybackPredicate with the active-streams count so both agree on what a session is
func (s *Server) collectNowPlaying() (gin.H, error) {
	entries, err := s.nowPlayingEntries()
	if err != nil {
		return nil, err
	}
	return gin.H{
		"entries":         entries,
		"active_sessions": s.transcoder.ActiveSessionCount(transcoderSessionWindow),
	}, nil
}

func (s *Server) nowPlayingEntries() ([]nowPlayingEntry, error) {
	rows, err := s.db.Query(`
		SELECT u.id, u.username, COALESCE(u.first_name, ''), u.avatar_file, m.id, mf.id, m.title, COALESCE(mf.title, ''),
		       ` + episodeColumnSQL("mf.id", "ts.season_number") + `, ` + episodeColumnSQL("mf.id", "te.episode_number") + `, ` + episodeColumnSQL("mf.id", "te.title") + `,
		       m.media_type, COALESCE(m.poster_url, ''), ` + squarePosterSQL + `, COALESCE(mf.duration_seconds, 0),
		       COALESCE(ps.current_time_seconds, 0), ps.updated_at, COALESCE(ps.paused, FALSE),
		       COALESCE(ps.device_id, ''), COALESCE(d.name, ''), COALESCE(d.platform, ''),
		       COALESCE(d.form_factor, ''), COALESCE(d.model, ''), COALESCE(d.os_version, ''),
		       COALESCE(d.app_version, ''), COALESCE(d.user_agent, '')
		FROM playback_state ps
		JOIN users u ON u.id = ps.user_id
		JOIN media_files mf ON mf.id = ps.media_file_id
		JOIN media m ON m.id = mf.media_id
		LEFT JOIN devices d ON d.device_id = ps.device_id
		WHERE ` + s.activePlaybackPredicate() + `
		ORDER BY LOWER(COALESCE(NULLIF(u.first_name, ''), u.username)), LOWER(u.username), ps.device_id, mf.id
		LIMIT 50
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := []nowPlayingEntry{}
	for rows.Next() {
		var e nowPlayingEntry
		var identity deviceIdentity
		var avatarFile sql.NullString
		if err := rows.Scan(&e.UserID, &e.Username, &e.FirstName, &avatarFile, &e.MediaID, &e.MediaFileID, &e.Title, &e.FileTitle,
			&e.SeasonNumber, &e.EpisodeNumber, &e.EpisodeTitle, &e.MediaType, &e.PosterURL, &e.SquarePoster, &e.DurationSeconds, &e.PositionSeconds, &e.UpdatedAt, &e.Paused,
			&e.DeviceID, &identity.Name, &identity.Platform, &identity.FormFactor, &identity.Model,
			&identity.OSVersion, &identity.AppVersion, &identity.UserAgent); err != nil {
			s.logDebug("active sessions: skipped a row that failed to scan: %v", err)
			continue
		}
		described := describeDevice(identity)
		e.Device, e.DeviceDetail, e.DeviceForm = described.Label, described.Detail, described.FormFactor
		e.AvatarURL = avatarURL(avatarFile)
		e.Stream = s.streamModeOf(e.UserID, e.MediaFileID, e.DeviceID)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// Intel and AMD report the device only, since their utilization counters need a capability a rootless container lacks
func (s *Server) collectGPUStats(ctx context.Context) gin.H {
	caps := s.transcoder.Capabilities()
	switch caps.Selected {
	case transcode.HWNVENC:
		stats, ok := transcode.NvidiaGPUStats(ctx)
		if !ok {
			return gin.H{"available": false}
		}
		return gin.H{
			"available":    true,
			"backend":      string(caps.Selected),
			"name":         stats.Name,
			"gpu_util":     stats.GPUUtil,
			"enc_util":     stats.EncoderUtil,
			"dec_util":     stats.DecoderUtil,
			"temp_c":       stats.TempC,
			"mem_used_mb":  stats.MemUsedMB,
			"mem_total_mb": stats.MemTotalMB,
		}
	case transcode.HWQSV, transcode.HWVAAPI:
		return gin.H{
			"available": true,
			"backend":   string(caps.Selected),
			"name":      caps.Summary(),
		}
	}
	return gin.H{"available": false}
}

type libraryStatistic struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	MediaCounts map[string]int `json:"media_counts"`
	Episodes    int            `json:"episodes"`
	Files       int            `json:"files"`
	SizeBytes   int64          `json:"size_bytes"`
}

// Free and total are zero when no volume of a library answered
func (s *Server) getServerStatistics(c *gin.Context) {
	libraries := []libraryStatistic{}
	stored, err := s.storedLibraryStats(c.Request.Context(), nil)
	if err != nil {
		s.logDebug("server statistics: library counts could not be read: %v", err)
	}
	for _, u := range stored {
		libraries = append(libraries, libraryStatistic{
			ID: u.ID.String(), Name: u.Name, Type: u.Type, MediaCounts: u.MediaCounts, Episodes: u.Episodes, Files: u.Files, SizeBytes: u.MediaBytes,
		})
	}
	free, total := s.mediaVolumeSpace(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"libraries": libraries, "media_free_bytes": free, "media_total_bytes": total})
}

// How long the overview waits for the media disks, shorter than a health check because somebody is looking at the page
const mediaVolumeWait = 2 * time.Second

// Each volume counts once however many library folders it holds
func (s *Server) mediaVolumeSpace(ctx context.Context) (free, total uint64) {
	folders, err := s.libraryFolders(ctx)
	if err != nil {
		s.logDebug("server statistics: library folders could not be read: %v", err)
		return 0, 0
	}
	ctx, cancel := context.WithTimeout(ctx, mediaVolumeWait)
	defer cancel()
	states := make([]volumeState, len(folders))
	var wg sync.WaitGroup
	for i, folder := range folders {
		wg.Go(func() {
			state, answered := probeWithin(ctx, &s.health, "volume:"+folder.root, func() volumeState {
				usage, err := volumeUsage(folder.root)
				return volumeState{usage: usage, err: err}
			})
			if answered && state.err == nil {
				states[i] = state
			}
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, state := range states {
		if state.usage.Total == 0 || seen[state.usage.Volume] {
			continue
		}
		seen[state.usage.Volume] = true
		free += state.usage.Free
		total += state.usage.Total
	}
	return free, total
}
