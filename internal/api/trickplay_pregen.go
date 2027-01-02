// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Background sweep that builds seek previews for the whole library ahead of playback, holding by default while anybody watches

package api

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const (
	pregenPriorityLow    = "low"
	pregenPriorityNormal = "normal"
)

// How often a held file, a file waiting for a retry and the settings are looked at again
var pregenIdlePoll = 15 * time.Second

var (
	trickplayPregenRunning   atomic.Bool
	trickplayPregenHolding   atomic.Int32
	trickplayPregenDone      atomic.Int64
	trickplayPregenGenerated atomic.Int64
	trickplayPregenTotal     atomic.Int64
)

type pregenTarget struct {
	id       uuid.UUID
	path     string
	title    string
	duration float64
	indexed  bool
	source   pregenSource
}

type pregenSource struct {
	Size  int64 `json:"size"`
	MTime int64 `json:"mtime"`
}

type pregenResult struct {
	target    pregenTarget
	generated bool
	err       error
	took      time.Duration
}

type pregenRetry struct {
	target pregenTarget
	at     time.Time
}

// The files a run left at the cache cap, so the admin keeps being told, and the ones nothing could be decoded from, so they are not tried until they change
type pregenState struct {
	LeftAtCapacity int                        `json:"left_at_capacity"`
	Failed         map[uuid.UUID]pregenSource `json:"failed,omitempty"`
}

const pregenStateKey = "trickplay_pregen_state"

// Faults of the host or the mount as ffmpeg and ffprobe word them, since their exit reaches the server only as text
var pregenHostFaults = []string{
	"signal:", "no space left", "disk quota exceeded", "permission denied", "read-only file system", "no such file",
	"input/output error", "stale file handle", "transport endpoint", "cannot allocate memory", "too many open files",
}

// Reports whether the file caused the failure, so that every later try ends the same way
func pregenFailureStays(err error) bool {
	var system syscall.Errno
	if errors.As(err, &system) || errors.Is(err, exec.ErrNotFound) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ffmpegrun.ErrBusy) || errors.Is(err, transcode.ErrManagerClosed) {
		return false
	}
	text := strings.ToLower(err.Error())
	return !slices.ContainsFunc(pregenHostFaults, func(fault string) bool { return strings.Contains(text, fault) })
}

// Manual runs ignore the enabled setting, so the admin UI can pregen once without leaving the schedule on
func (s *Server) sweepTrickplayPregen(manual bool) {
	if !trickplayPregenRunning.CompareAndSwap(false, true) {
		return
	}
	s.notifySchedules()
	defer trickplayPregenRunning.Store(false)
	defer s.writeJobStamp("trickplay_pregen")

	// An index still empty after an upgrade would queue every file that already has previews
	s.ensureTrickplayIndex()
	files, err := s.pregenFiles()
	if err != nil {
		s.sweepLogf("warn", "Trickplay pregen: file query failed: %v", err)
		return
	}
	baseDir := s.trickplayBaseDir()
	state := s.loadPregenState()
	earlier := state.Failed
	state.Failed = map[uuid.UUID]pregenSource{}
	var queue []pregenTarget
	cached, unreachable, unreadable := 0, 0, 0
	for _, f := range files {
		if s.bgCtx().Err() != nil {
			return
		}
		if f.indexed {
			cached++
			continue
		}
		failedOn, failed := earlier[f.id]
		if failed {
			state.Failed[f.id] = failedOn
		}
		fullPath := mediapath.Resolve(s.config.MediaPath, f.path)
		info, err := os.Stat(fullPath)
		if err != nil {
			s.logDebug("Trickplay pregen: %s unreachable, skipping", f.path)
			unreachable++
			continue
		}
		f.source = pregenSource{Size: info.Size(), MTime: info.ModTime().UnixNano()}
		if failed && failedOn == f.source {
			unreadable++
			continue
		}
		queue = append(queue, f)
	}

	// Counted against every reachable file, so a run that starts after a restart shows the sets that already exist
	trickplayPregenTotal.Store(int64(len(files) - unreachable))
	trickplayPregenDone.Store(int64(cached + unreadable))
	trickplayPregenGenerated.Store(0)
	s.notifySchedules()

	if len(queue) == 0 {
		state.LeftAtCapacity = 0
		s.savePregenState(state)
		s.logDebug("Trickplay pregen: nothing to do (%d cached, %d unreachable, %d unreadable since an earlier run)", cached, unreachable, unreadable)
		return
	}
	s.sweepLogf("info", "Trickplay pregen: %d of %d files need previews", len(queue), len(files))

	runCtx, cancel := context.WithCancel(s.bgCtx())
	defer cancel()
	playback := &pregenPlayback{read: s.activeVideoFiles}
	results := make(chan pregenResult, transcode.MaxPregenWorkers)
	ticker := time.NewTicker(pregenIdlePoll)
	defer ticker.Stop()
	var retries []pregenRetry
	generated, failed, running := 0, 0, 0
	stopping, atCapacity := false, false

	for {
		settings := s.currentJobsSettings()
		if !stopping && !manual && !settings.TrickplayPregenEnabled {
			s.sweepLogf("info", "Trickplay pregen: disabled mid-sweep, stopping (%d generated)", generated)
			stopping = true
			cancel()
		}
		if !stopping && runCtx.Err() != nil {
			stopping = true
		}
		if !stopping && s.pregenCacheFull() {
			stopping, atCapacity = true, true
		}
		now := time.Now()
		kept := retries[:0]
		for _, retry := range retries {
			if now.After(retry.at) {
				queue = append(queue, retry.target)
			} else {
				kept = append(kept, retry)
			}
		}
		retries = kept
		for !stopping && running < settings.TrickplayPregenWorkers && len(queue) > 0 {
			target := queue[0]
			queue = queue[1:]
			running++
			class := pregenWorkClass(settings.TrickplayPregenPriority)
			go func() { results <- s.pregenFile(runCtx, baseDir, target, class, playback) }()
		}
		if running == 0 && (stopping || (len(queue) == 0 && len(retries) == 0)) {
			break
		}

		select {
		case result := <-results:
			running--
			switch {
			case errors.Is(result.err, transcode.ErrTrickplayBusy) || errors.Is(result.err, transcode.ErrTrickplayPreempted):
				// The viewer's own run owns the file, so the sweep looks again once that run had time to publish
				retries = append(retries, pregenRetry{target: result.target, at: time.Now().Add(pregenIdlePoll)})
				continue
			case result.err != nil && runCtx.Err() != nil:
				continue
			case result.err != nil:
				failed++
				if pregenFailureStays(result.err) {
					state.Failed[result.target.id] = result.target.source
				}
				s.sweepLogf("warn", "Trickplay generation failed for %s, %s: %v", result.target.title, filepath.Base(result.target.path), result.err)
			case result.generated:
				generated++
				trickplayPregenGenerated.Add(1)
				s.sweepLogf("info", "Trickplay generated: %s, %s (%s)", result.target.title, filepath.Base(result.target.path), result.took.Round(time.Second))
			}
			trickplayPregenDone.Add(1)
			s.notifySchedules()
		case <-ticker.C:
		}
	}

	left := int(trickplayPregenTotal.Load() - trickplayPregenDone.Load())
	switch {
	case atCapacity:
		s.sweepLogf("info", "Trickplay pregen: cache near capacity, stopping (%d generated, %d left)", generated, left)
		state.LeftAtCapacity = left
	case left <= 0:
		s.sweepLogf("info", "Trickplay pregen finished: %d generated, %d failed, %d cached, %d unreachable, %d unreadable since an earlier run", generated, failed, cached, unreachable, unreadable)
		state.LeftAtCapacity = 0
	default:
		s.sweepLogf("info", "Trickplay pregen stopped: %d generated, %d failed, %d left", generated, failed, left)
	}
	s.savePregenState(state)
}

// Sets made from an older copy stay indexed until somebody plays the file, and the manifest check regenerates them then
func (s *Server) pregenFiles() ([]pregenTarget, error) {
	libraries, err := s.trickplayLibraries()
	if err != nil || len(libraries) == 0 {
		return nil, err
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT mf.id, mf.file_path, m.title, COALESCE(mf.duration_seconds, 0), ts.media_file_id IS NOT NULL
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		LEFT JOIN trickplay_sets ts ON ts.media_file_id = mf.id
		WHERE m.media_type IN `+mediatype.VisualSQL+`
		  AND COALESCE(mf.video_codec, '') <> ''
		  AND mf.missing_since IS NULL AND m.missing_since IS NULL
		  AND m.library_id IN `+database.In(1, len(libraries))+`
		ORDER BY mf.created_at DESC
	`, database.Expand(nil, libraries)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []pregenTarget
	for rows.Next() {
		var f pregenTarget
		if err := rows.Scan(&f.id, &f.path, &f.title, &f.duration, &f.indexed); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// Generating into a full cache would only churn the oldest entries out and back in
func (s *Server) pregenCacheFull() bool {
	maxBytes := s.trickplayCacheMaxBytes()
	if maxBytes <= 0 {
		return false
	}
	size, err := s.trickplayCacheBytes(s.bgCtx())
	if err != nil {
		s.sweepLogf("warn", "Trickplay pregen: could not read cache size: %v", err)
		return false
	}
	return size >= maxBytes-maxBytes/20
}

func pregenWorkClass(priority string) ffmpegrun.WorkClass {
	if priority == pregenPriorityNormal {
		return ffmpegrun.PreviewNormal
	}
	return ffmpegrun.Preview
}

func (s *Server) pregenFile(ctx context.Context, baseDir string, target pregenTarget, class ffmpegrun.WorkClass, playback *pregenPlayback) pregenResult {
	started := time.Now()
	fullPath := mediapath.Resolve(s.config.MediaPath, target.path)
	duration := target.duration
	if duration <= 0 {
		info, err := transcode.ProbeInBackground(ctx, transcode.FFprobeBin, fullPath)
		if err != nil {
			return pregenResult{target: target, err: err}
		}
		duration = info.Duration
	}
	hold := func(ctx context.Context) error { return s.holdForPlayback(ctx, target.id, playback) }
	published := func(bytes int64) { s.recordTrickplaySet(target.id, bytes) }
	generated, err := transcode.GenerateTrickplaySync(ctx, transcode.FFmpegBin, baseDir, target.id.String(), fullPath, duration, s.currentTranscodingSettings().TrickplayInterval, class, hold, published)
	return pregenResult{target: target, generated: generated, err: err, took: time.Since(started)}
}

// What plays right now, read once for every held file so four of them do not each query the database
type pregenPlayback struct {
	read  func() (map[uuid.UUID]bool, error)
	mu    sync.Mutex
	at    time.Time
	files map[uuid.UUID]bool
	err   error
}

func (p *pregenPlayback) current() (map[uuid.UUID]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.at) >= min(pregenIdlePoll, 5*time.Second) {
		p.files, p.err = p.read()
		p.at = time.Now()
	}
	return p.files, p.err
}

// Holds while a video plays or playback cannot be read, and hands the file somebody plays to their own run
func (s *Server) holdForPlayback(ctx context.Context, fileID uuid.UUID, playback *pregenPlayback) error {
	holding := false
	defer func() {
		if holding {
			s.pregenHoldEnded()
		}
	}()
	for {
		if !settingsval.BoolDefault(s.currentJobsSettings().TrickplayPregenPauseForPlayback, true) {
			return nil
		}
		playing, err := playback.current()
		if err == nil && playing[fileID] {
			return transcode.ErrTrickplayPreempted
		}
		if err == nil && len(playing) == 0 {
			return nil
		}
		if !holding {
			holding = true
			s.pregenHoldStarted(len(playing), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pregenIdlePoll):
		}
	}
}

func (s *Server) pregenHoldStarted(playing int, err error) {
	if trickplayPregenHolding.Add(1) != 1 {
		return
	}
	if err != nil {
		s.sweepLogf("warn", "Trickplay pregen: could not read what is playing, holding: %v", err)
	} else {
		s.sweepLogf("info", "Trickplay pregen: holding while %d videos play", playing)
	}
	s.notifySchedules()
}

func (s *Server) pregenHoldEnded() {
	if trickplayPregenHolding.Add(-1) != 0 {
		return
	}
	s.sweepLogf("info", "Trickplay pregen: playback ended, resuming")
	s.notifySchedules()
}

func (s *Server) loadPregenState() pregenState {
	state, err := loadAppSetting(s.db, pregenStateKey, pregenState{})
	if err != nil {
		s.logDebug("trickplay pregen state load failed: %v", err)
	}
	return state
}

func (s *Server) savePregenState(state pregenState) {
	if err := saveAppSetting(s.db, pregenStateKey, state); err != nil {
		s.sweepLogf("warn", "Trickplay pregen: could not save its state: %v", err)
	}
	s.checkTrickplayCapacity()
}

// Video libraries preview unless their saved flag says no. The flag is read in Go since SQLite hands JSON true to SQL as 1
func libraryTrickplayEnabled(libraryType string, advanced map[string]any) bool {
	if mediatype.IsAudioLibrary(libraryType) {
		return false
	}
	if enabled, ok := advanced["trickplay_enabled"].(bool); ok {
		return enabled
	}
	switch libraryType {
	case "movie", "tv", "documentary":
		return true
	}
	return false
}

// Every library by id with one flag its type and advanced settings decide
func (s *Server) libraryFlags(flag func(libraryType string, advanced map[string]any) bool) (map[uuid.UUID]bool, error) {
	rows, err := s.db.QueryContext(s.bgCtx(), `SELECT id, library_type, advanced_settings FROM libraries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	flags := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		var libraryType string
		var advanced []byte
		if err := rows.Scan(&id, &libraryType, &advanced); err != nil {
			return nil, err
		}
		flags[id] = flag(libraryType, settingsval.JSONMap(advanced))
	}
	return flags, rows.Err()
}

func (s *Server) trickplayLibraries() ([]uuid.UUID, error) {
	flags, err := s.libraryFlags(libraryTrickplayEnabled)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for id, enabled := range flags {
		if enabled {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *Server) trickplayEnabledForFile(fileID uuid.UUID) bool {
	var libraryType string
	var advanced []byte
	err := s.db.QueryRowContext(s.bgCtx(), `
		SELECT l.library_type, l.advanced_settings
		FROM media_files mf
		JOIN media m ON m.id = mf.media_id
		JOIN libraries l ON l.id = m.library_id
		WHERE mf.id = $1
	`, fileID).Scan(&libraryType, &advanced)
	return err == nil && libraryTrickplayEnabled(libraryType, settingsval.JSONMap(advanced))
}

func (s *Server) armTrickplay(fileID uuid.UUID, inputPath string, duration float64) bool {
	if !s.trickplayEnabledForFile(fileID) {
		return false
	}
	published := func(bytes int64) { s.recordTrickplaySet(fileID, bytes) }
	return transcode.EnsureTrickplay(s.bgCtx(), transcode.FFmpegBin, s.trickplayBaseDir(), fileID.String(), inputPath, duration, s.currentTranscodingSettings().TrickplayInterval, published)
}
