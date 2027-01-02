// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package transcode runs ffmpeg for playback and offline use, HLS sessions with per-variant writers, downloads, trickplay and hardware detection
package transcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/workgroup"
	"github.com/google/uuid"
)

var ErrSessionClosed = errors.New("session closed")

// The API answers it with a quick 404, since no relaunch can produce a segment the track ends before
var ErrSegmentPastEnd = errors.New("segment lies past the end of the track")

var ErrNoVideoStream = errors.New("no video stream found")

// The API maps it to the same 503 as the busy case, so a player retries against the restarted server
var ErrManagerClosed = errors.New("transcoder shutting down")

type ManagerConfig struct {
	FFmpegPath         string
	FFprobePath        string
	CacheDir           string
	SegmentDuration    float64
	SessionIdleTimeout time.Duration
	MaxConcurrentJobs  int
	FFmpegThreads      int
	MaxLiveWriters     int
	EnableRemux        bool
	MaxCacheBytes      int64
	AheadHigh          int
	AheadLow           int
	SeekThreshold      int
	HWProbe            bool
	Debug              func() bool
}

// ctx is rooted at Background, so a writer outlives the request that started it but never the process
type Manager struct {
	cfg           ManagerConfig
	detectedCaps  *Capabilities
	effCaps       atomic.Pointer[Capabilities]
	swPreset      atomic.Pointer[string]
	ffmpegSlots   chan struct{}
	ffmpegThreads int
	liveWriters   atomic.Int64
	lastPrune     atomic.Int64
	lastPruneSize atomic.Int64
	mu            sync.Mutex
	sessions      map[string]*Session
	removed       map[string]time.Time
	damaged       map[string]sourceDamage
	noDecoder     sync.Map
	closed        bool

	ctx    context.Context
	cancel context.CancelFunc
	gate   workgroup.Gate
}

const (
	// Stopped writers free a slot, so the writer sweep runs far more often than the session reap
	sessionReapInterval = time.Minute
	writerSweepInterval = 5 * time.Second
	// How long a closing session waits for its ffmpegs before giving up on removing its cache dir
	sessionDrainTimeout = 5 * time.Second

	defaultAheadHigh     = 16
	defaultAheadLow      = 10
	defaultSeekThreshold = 20
)

func normalizeThrottleBand(high, low, seek int) (int, int, int) {
	if high <= 0 {
		high = defaultAheadHigh
	}
	if low <= 0 {
		low = defaultAheadLow
	}
	if seek <= 0 {
		seek = defaultSeekThreshold
	}
	if !(0 < low && low < high && high < seek) {
		logbuffer.Logf("warn", "transcode", "Ignoring the invalid throttle band low=%d high=%d seek=%d, using the defaults %d/%d/%d", low, high, seek, defaultAheadLow, defaultAheadHigh, defaultSeekThreshold)
		return defaultAheadHigh, defaultAheadLow, defaultSeekThreshold
	}
	return high, low, seek
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.SegmentDuration <= 0 {
		cfg.SegmentDuration = 4
	}
	if cfg.SessionIdleTimeout <= 0 {
		cfg.SessionIdleTimeout = 5 * time.Minute
	}
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = FFmpegBin
	}
	if cfg.FFprobePath == "" {
		cfg.FFprobePath = FFprobeBin
	}
	if cfg.MaxConcurrentJobs <= 0 {
		cfg.MaxConcurrentJobs = min(max(runtime.NumCPU()/2, 1), 3)
	}
	ffmpegrun.ConfigureLimits(cfg.MaxConcurrentJobs)
	if cfg.MaxLiveWriters <= 0 {
		cfg.MaxLiveWriters = max(2*cfg.MaxConcurrentJobs, 2)
	}
	if cfg.FFmpegThreads <= 0 {
		cfg.FFmpegThreads = defaultThreadsForHost(cfg.MaxLiveWriters)
	}
	if cfg.MaxCacheBytes <= 0 {
		cfg.MaxCacheBytes = 10 << 30
	}
	cfg.AheadHigh, cfg.AheadLow, cfg.SeekThreshold = normalizeThrottleBand(cfg.AheadHigh, cfg.AheadLow, cfg.SeekThreshold)
	cfg.CacheDir = prepareCacheDir(cfg.CacheDir)
	purgeCacheDir(cfg.CacheDir)
	// Shutdown closes this process-wide gate, and only a process that builds a second manager, as the tests do, needs it reopened
	renderGate.Open()

	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:           cfg,
		detectedCaps:  detectCapabilities(ctx, hostDetection(), cfg.FFmpegPath, cfg.HWProbe),
		ffmpegSlots:   make(chan struct{}, cfg.MaxConcurrentJobs),
		ffmpegThreads: cfg.FFmpegThreads,
		sessions:      map[string]*Session{},
		ctx:           ctx,
		cancel:        cancel,
	}
	logbuffer.Logf("info", "transcode", "Software encoding will use %d threads per stream on %d cores, up to %d live writers",
		cfg.FFmpegThreads, runtime.NumCPU(), cfg.MaxLiveWriters)
	m.goManaged(m.reapLoop)
	return m
}

// Starts a manager-owned goroutine that Shutdown waits for
func (m *Manager) goManaged(fn func()) {
	if !m.gate.Enter() {
		return
	}
	go func() {
		defer m.gate.Leave()
		fn()
	}()
}

func (m *Manager) debugEnabled() bool {
	return m != nil && m.cfg.Debug != nil && m.cfg.Debug()
}

// Empty or "auto" derives the preset from the host size, since a small machine cannot sustain the default
func (m *Manager) SetSoftwarePreset(preset string) {
	preset = strings.ToLower(strings.TrimSpace(preset))
	if preset == "" || preset == "auto" || !ValidSoftwarePreset(preset) {
		preset = autoSoftwarePreset(runtime.NumCPU())
	}
	m.swPreset.Store(&preset)
}

func (m *Manager) softwarePreset() string {
	if p := m.swPreset.Load(); p != nil {
		return *p
	}
	return autoSoftwarePreset(runtime.NumCPU())
}

func (m *Manager) Capabilities() *Capabilities {
	if c := m.effCaps.Load(); c != nil {
		return c
	}
	return m.detectedCaps
}

// Lets the admin see a refusal instead of only the server log
type EncoderPreferenceResult struct {
	Applied  HWAccel
	Rejected bool
	Reason   string
}

// Overrides this host cannot run are refused rather than half-applied
func (m *Manager) SetEncoderPreference(override string) EncoderPreferenceResult {
	eff := *m.detectedCaps
	override = strings.ToLower(strings.TrimSpace(override))
	result := EncoderPreferenceResult{}
	switch override {
	case "software":
		eff.Selected = HWNone
	case "", "auto":
	default:
		if sel, ok := forcedSelection(m.detectedCaps, override); ok {
			eff.Selected = sel
		} else {
			result.Rejected = true
			result.Reason = m.detectedCaps.unavailableReason(hwAccelFromName(override))
			logbuffer.Logf("warn", "transcode", "Encoder override %q is unavailable on this host, keeping %s. %s", override, eff.Selected, result.Reason)
		}
	}
	m.effCaps.Store(&eff)
	result.Applied = eff.Selected
	return result
}

// Takes effect while the server runs, so an admin filling the disk does not have to restart to stop it
func (m *Manager) SetMaxCacheBytes(b int64) {
	if b <= 0 {
		b = 10 << 30
	}
	m.mu.Lock()
	m.cfg.MaxCacheBytes = b
	m.mu.Unlock()
}

func (m *Manager) maxCacheBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.MaxCacheBytes
}

func (m *Manager) SetSegmentDuration(d float64) {
	if d <= 0 {
		d = 4
	}
	m.mu.Lock()
	m.cfg.SegmentDuration = d
	m.mu.Unlock()
}

type SessionOptions struct {
	FileID            string
	InputPath         string
	MaxHeight         int
	MaxBitrateKbps    int
	SegmentDuration   float64
	UserID            string
	Info              *MediaInfo
	AudioStreamIndex  *int
	BurnSubtitleIndex *int
	AudioCopy         string
	ForceEncode       bool
}

func (m *Manager) CreateSession(ctx context.Context, opts SessionOptions) (*Session, error) {
	if err := m.waitForWriterCapacity(ctx); err != nil {
		return nil, err
	}
	sess, err := m.buildSession(ctx, uuid.NewString(), opts)
	if err != nil {
		return nil, err
	}
	if err := m.register(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// Reclaims abandoned writers and waits for their processes to return capacity
func (m *Manager) waitForWriterCapacity(ctx context.Context) error {
	if int(m.liveWriters.Load()) < m.cfg.MaxLiveWriters {
		return ctx.Err()
	}
	var stopped []<-chan struct{}
	for _, sess := range m.liveSessions() {
		stopped = append(stopped, sess.reapWriters(m.abandonedWriterTimeout(), -1, -1, false)...)
	}
	drain, cancel := context.WithTimeout(ctx, sessionDrainTimeout)
	defer cancel()
	for _, done := range stopped {
		select {
		case <-done:
		case <-drain.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return ffmpegrun.ErrBusy
		}
		if int(m.liveWriters.Load()) < m.cfg.MaxLiveWriters {
			return nil
		}
	}
	if int(m.liveWriters.Load()) < m.cfg.MaxLiveWriters {
		return ctx.Err()
	}
	return ffmpegrun.ErrBusy
}

// Each slot reserves one video and one audio writer from the same session
func (m *Manager) acquireWriterSlot() bool {
	for {
		active := m.liveWriters.Load()
		if active >= int64(m.cfg.MaxLiveWriters) {
			return false
		}
		if m.liveWriters.CompareAndSwap(active, active+1) {
			return true
		}
	}
}

func (s *Session) acquireWriterSlot(audio bool) bool {
	s.writerSlotsMu.Lock()
	defer s.writerSlotsMu.Unlock()
	video, sound := s.videoSlots, s.audioSlots
	if audio {
		sound++
	} else {
		video++
	}
	if max(video, sound) > max(s.videoSlots, s.audioSlots) && !s.manager.acquireWriterSlot() {
		return false
	}
	s.videoSlots, s.audioSlots = video, sound
	return true
}

func (s *Session) releaseWriterSlot(audio bool) {
	s.writerSlotsMu.Lock()
	defer s.writerSlotsMu.Unlock()
	before := max(s.videoSlots, s.audioSlots)
	if audio {
		s.audioSlots--
	} else {
		s.videoSlots--
	}
	if max(s.videoSlots, s.audioSlots) < before {
		s.manager.liveWriters.Add(-1)
	}
}

// Checks under the lock Shutdown snapshots under, or a late session would never close
func (m *Manager) register(sess *Session) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.closeSession(context.Background(), sess)
		return ErrManagerClosed
	}
	m.sessions[sess.ID] = sess
	m.mu.Unlock()
	return nil
}

// Keeps the playlist URLs a client still holds working after an idle reap or a server restart
func (m *Manager) ResurrectSession(ctx context.Context, id string, opts SessionOptions) (*Session, error) {
	m.mu.Lock()
	if sess, ok := m.sessions[id]; ok && !sess.IsClosed() {
		m.mu.Unlock()
		sess.Touch()
		return sess, nil
	}
	at, removed := m.removed[id]
	m.mu.Unlock()
	if removed && time.Since(at) <= removedSessionMemory {
		return nil, ErrSessionClosed
	}

	if err := m.waitForWriterCapacity(ctx); err != nil {
		return nil, err
	}

	sess, err := m.buildSession(ctx, id, opts)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing, ok := m.sessions[id]; ok && !existing.IsClosed() {
		m.mu.Unlock()
		m.closeSession(context.Background(), sess)
		existing.Touch()
		return existing, nil
	}
	if m.closed {
		m.mu.Unlock()
		m.closeSession(context.Background(), sess)
		return nil, ErrManagerClosed
	}
	m.sessions[id] = sess
	m.mu.Unlock()

	return sess, nil
}

// Constructs but does not register a session with the given id
func (m *Manager) buildSession(ctx context.Context, id string, opts SessionOptions) (*Session, error) {
	m.mu.Lock()
	segmentDuration := m.cfg.SegmentDuration
	cacheDir := m.cfg.CacheDir
	ffprobePath := m.cfg.FFprobePath
	m.mu.Unlock()
	if opts.SegmentDuration > 0 {
		segmentDuration = opts.SegmentDuration
	}

	info := opts.Info
	if info == nil {
		probed, err := ProbeCached(ctx, ffprobePath, opts.InputPath)
		if err != nil {
			return nil, fmt.Errorf("probe failed: %w", err)
		}
		info = probed
	}
	video := info.PrimaryVideo()
	if video == nil {
		return nil, ErrNoVideoStream
	}
	burn := burnInFor(info, opts.BurnSubtitleIndex)
	if opts.BurnSubtitleIndex != nil && burn == nil {
		return nil, fmt.Errorf("subtitle stream %d is not an available bitmap subtitle", *opts.BurnSubtitleIndex)
	}

	sess := &Session{
		ID:              id,
		FileID:          opts.FileID,
		UserID:          opts.UserID,
		InputPath:       opts.InputPath,
		Info:            info,
		Duration:        info.Duration,
		SegmentDuration: segmentDuration,
		Dir:             filepath.Join(cacheDir, id),
		manager:         m,
		inflight:        map[string]*produceState{},
		lastAccess:      time.Now(),
	}
	sess.ctx, sess.cancel = context.WithCancel(m.ctx)
	if stamp, err := renderSource(opts.InputPath); err == nil {
		sess.sourceStamp = stamp
	}
	sess.SegmentCount = max(int(math.Ceil(info.Duration/segmentDuration)), 1)
	srcBitrate := video.BitRate
	if srcBitrate <= 0 {
		srcBitrate = info.BitRate
	}
	sess.burnSubtitle = burn
	if burn != nil {
		if blocker := m.Capabilities().burnCUDABlocker(hdrFromStream(video)); blocker != "" {
			logbuffer.Logf("info", "transcode", "Session %s burns subtitles in software, because %s", id, blocker)
		}
	}
	// Listing the keyframes reads the whole file, which a remote one is too slow for
	if !opts.ForceEncode && m.cfg.EnableRemux && !remotemedia.Streamed(opts.InputPath) && sess.burnSubtitle == nil && CopyableH264(video) && (opts.MaxHeight == 0 || video.Height <= opts.MaxHeight) {
		if times, err := probeKeyframes(ctx, ffprobePath, opts.InputPath); err == nil {
			if grid, ok := remuxGrid(times, info.Duration); ok {
				sess.Remux = true
				sess.videoSegTimes = grid
				sess.Variants = []Variant{remuxVariant(video, srcBitrate)}
			}
		}
	}
	if !sess.Remux {
		sess.Variants = buildVariants(video, srcBitrate, opts.MaxHeight, opts.MaxBitrateKbps)
	}
	// Resurrected sessions take the codec their playlists declare, and a file whose tracks do not share that codec gets the AAC renditions
	audioCopy := opts.AudioCopy
	if audioCopy != hlsUniformAudioCodec(info) {
		audioCopy = ""
	}
	sess.Audios = buildAudioRenditions(info, opts.AudioStreamIndex, audioCopy)
	declareAudio(sess.Variants, sess.Audios)
	sess.Subtitles = BuildSubtitleRenditions(info, opts.InputPath)
	audioIndexes := make([]int, len(sess.Audios))
	for i, a := range sess.Audios {
		audioIndexes[i] = a.StreamIndex
	}
	if ends, ok := probeTrackEnds(ctx, ffprobePath, opts.InputPath, info.Duration, segmentDuration, video.Index, audioIndexes); ok && ends.breakOff(info) {
		// The playlist keeps its stated length, so a player runs into the damage instead of taking it for the end
		m.noteDamage(opts.InputPath, sess.sourceStamp, ends.videoLastPTS)
	} else if ok {
		sess.videoLastPTS, sess.audioLastPTS, sess.audioEnd = ends.videoLastPTS, ends.audioLastPTS, ends.audioEnd
	}

	// The dir is clean here, since a reaped session's dir is removed and startup purges the whole cache
	if err := os.MkdirAll(sess.Dir, 0o755); err != nil {
		fallbackBase := prepareCacheDir(filepath.Join(os.TempDir(), "matinee-hls"))
		if fallbackBase != cacheDir {
			sess.Dir = filepath.Join(fallbackBase, id)
			if fallbackErr := os.MkdirAll(sess.Dir, 0o755); fallbackErr == nil {
				m.mu.Lock()
				m.cfg.CacheDir = fallbackBase
				m.mu.Unlock()
			} else {
				return nil, errors.Join(
					fmt.Errorf("could not create the session dir %s: %w", filepath.Join(cacheDir, id), err),
					fmt.Errorf("the fallback %s failed too: %w", sess.Dir, fallbackErr),
				)
			}
		} else {
			return nil, fmt.Errorf("failed to create session dir %s: %w", sess.Dir, err)
		}
	}

	return sess, nil
}

// Unrelated files in a misconfigured cache root must survive both startup and budget pruning
func purgeCacheDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if isSessionCacheDir(e) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	// Restart is a fresh attempt at every subtitle track, and the purge keeps the marker directory from growing forever
	_ = os.RemoveAll(subtitleFailDir(dir))
}

func isSessionCacheDir(entry os.DirEntry) bool {
	_, err := uuid.Parse(entry.Name())
	return entry.IsDir() && len(entry.Name()) == 36 && err == nil
}

func prepareCacheDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), "matinee-hls")
	}
	if err := EnsureWritableDir(dir); err == nil {
		return dir
	}

	fallback := filepath.Join(os.TempDir(), "matinee-hls")
	if fallback != dir {
		if err := EnsureWritableDir(fallback); err == nil {
			logbuffer.Logf("warn", "transcode", "HLS cache %s is not writable, using %s", dir, fallback)
			return fallback
		}
	}
	return dir
}

// Proves the dir writable with a temp file, because MkdirAll alone returns nil for an existing but unwritable directory
func EnsureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return fsdiag.WritableDir(dir)
}

func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[id]
	return sess, ok
}

func (m *Manager) ActiveSessionCount(within time.Duration) int {
	if within <= 0 {
		within = 2 * time.Minute
	}
	cutoff := time.Now().Add(-within)
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, sess := range m.sessions {
		if sess.lastAccessAt().After(cutoff) {
			count++
		}
	}
	return count
}

// Requests that were on their way when a player gave its session back arrive within seconds
const removedSessionMemory = 10 * time.Minute

func (m *Manager) Remove(id string) {
	now := time.Now()
	m.mu.Lock()
	if _, ok := m.sessions[id]; ok {
		maps.DeleteFunc(m.removed, func(_ string, at time.Time) bool { return now.Sub(at) > removedSessionMemory })
		if m.removed == nil {
			m.removed = map[string]time.Time{}
		}
		m.removed[id] = now
	}
	m.mu.Unlock()
	m.release(id)
}

// Leaves the id free, so a player that comes back after a long pause gets the session rebuilt under the same URL
func (m *Manager) release(id string) {
	m.mu.Lock()
	sess, ok := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), sessionDrainTimeout)
	defer cancel()
	m.closeSession(ctx, sess)
}

func (m *Manager) RemoveUserFile(userID, fileID string) int {
	m.mu.Lock()
	var matched []*Session
	for id, sess := range m.sessions {
		if sess.UserID == userID && sess.FileID == fileID {
			matched = append(matched, sess)
			delete(m.sessions, id)
		}
	}
	m.mu.Unlock()
	for _, sess := range matched {
		ctx, cancel := context.WithTimeout(context.Background(), sessionDrainTimeout)
		m.closeSession(ctx, sess)
		cancel()
	}
	return len(matched)
}

// Dirs whose ffmpegs did not drain in time are left for the boot purge, or they would return as strays
func (m *Manager) closeSession(ctx context.Context, sess *Session) {
	sess.closed.Store(true)
	sess.cancel()
	sess.stopWriters()
	if !sess.gate.CloseAndWait(ctx) {
		logbuffer.Logf("warn", "transcode", "Session %s did not finish in time, leaving %s for the next startup purge", sess.ID, sess.Dir)
		return
	}
	if sess.Dir != "" {
		_ = os.RemoveAll(sess.Dir)
	}
}

// Refuses new sessions from the moment it starts
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	sessions := make([]*Session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		sessions = append(sessions, sess)
	}
	m.sessions = map[string]*Session{}
	m.mu.Unlock()

	m.cancel()
	renderGate.Close()
	globalProbeCache.mu.Lock()
	for _, call := range globalProbeCache.inflight {
		call.cancel()
	}
	globalProbeCache.mu.Unlock()
	for _, sess := range sessions {
		m.closeSession(ctx, sess)
	}
	if !m.gate.Wait(ctx) {
		logbuffer.Logf("warn", "transcode", "Transcoder shutdown timed out waiting for its background work")
		return
	}
	if !renderGate.CloseAndWait(ctx) {
		logbuffer.Logf("warn", "transcode", "Transcoder shutdown timed out waiting for offline renders")
	}
}

func (m *Manager) reapLoop() {
	sessions := time.NewTicker(sessionReapInterval)
	defer sessions.Stop()
	writers := time.NewTicker(writerSweepInterval)
	defer writers.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-writers.C:
			m.sweepIdleWriters()
		case <-sessions.C:
			now := time.Now()
			m.reapExpiredSessions(now)
			// The prune walk stats every cached segment, so an idle cache is only re-walked every few minutes
			interval := pruneInterval(m.lastPruneSize.Load(), m.maxCacheBytes())
			if now.Unix()-m.lastPrune.Load() >= int64(interval.Seconds()) {
				m.pruneCache()
			}
		}
	}
}

// Covers every live session, so a player that navigated away does not hold a slot until its session expires
func (m *Manager) sweepIdleWriters() {
	timeout := m.abandonedWriterTimeout()
	for _, sess := range m.liveSessions() {
		sess.reapWriters(timeout, -1, -1, false)
	}
}

// Always longer than the throttle lets a writer run ahead of its reader
func (m *Manager) abandonedWriterTimeout() time.Duration {
	m.mu.Lock()
	ahead := m.cfg.AheadHigh
	segment := m.cfg.SegmentDuration
	m.mu.Unlock()
	produced := time.Duration(3*float64(ahead)*segment) * time.Second
	if produced < 2*time.Minute {
		return 2 * time.Minute
	}
	return produced
}

func (m *Manager) reapExpiredSessions(now time.Time) []string {
	m.mu.Lock()
	timeout := m.cfg.SessionIdleTimeout
	var expired []string
	for id, sess := range m.sessions {
		if now.Sub(sess.lastAccessAt()) > timeout {
			expired = append(expired, id)
		}
	}
	m.mu.Unlock()
	for _, id := range expired {
		m.release(id)
	}
	return expired
}

func (m *Manager) liveSessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		out = append(out, sess)
	}
	return out
}

func pruneInterval(lastTotal, maxBytes int64) time.Duration {
	if maxBytes > 0 && lastTotal >= maxBytes/2 {
		return time.Minute
	}
	return 10 * time.Minute
}

// Files under a minute old are the writers' live window, and live sessions keep theirs up to 1.5x budget
func (m *Manager) pruneCache() {
	m.mu.Lock()
	cacheDir := m.cfg.CacheDir
	maxBytes := m.cfg.MaxCacheBytes
	sessions := make([]*Session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		if sess.Dir != "" {
			sessions = append(sessions, sess)
		}
	}
	m.mu.Unlock()

	var liveDirs []string
	var writerDirs []string
	now := time.Now()
	// Asking a session about its writers takes their locks, which a relaunch can hold for seconds, so the manager lock is gone by then
	for _, sess := range sessions {
		if now.Sub(sess.lastAccessAt()) < 10*time.Minute {
			liveDirs = append(liveDirs, sess.Dir+string(os.PathSeparator))
		}
		writerDirs = append(writerDirs, sess.runningWriterDirs()...)
	}
	if maxBytes <= 0 || cacheDir == "" {
		return
	}
	var files []prunable
	var total int64
	cutoff := now.Add(-time.Minute)
	_ = filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path != cacheDir && filepath.Dir(path) == cacheDir {
			if d.IsDir() && !isSessionCacheDir(d) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		name := d.Name()
		if strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".m3u8") || info.ModTime().After(cutoff) {
			return nil
		}
		// Segments a running writer may still produce must never go, since the writer will not rewrite them
		for _, dir := range writerDirs {
			if strings.HasPrefix(path, dir) {
				return nil
			}
		}
		live := false
		for _, dir := range liveDirs {
			if strings.HasPrefix(path, dir) {
				live = true
				break
			}
		}
		files = append(files, prunable{path: path, size: info.Size(), modTime: info.ModTime(), keep: live})
		return nil
	})
	m.lastPrune.Store(time.Now().Unix())
	m.lastPruneSize.Store(pruneOldest(files, total, maxBytes, maxBytes/2, os.Remove))
}

// The size the last prune walk left behind, zero until the first walk
func (m *Manager) CacheBytes() int64 {
	return m.lastPruneSize.Load()
}

type Variant struct {
	Name        string `json:"name"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	BitrateKbps int    `json:"bitrate_kbps"`
	Bandwidth   int    `json:"bandwidth"`
	Codecs      string `json:"codecs"`
}

// Codec is empty for an AAC encode, and names the source codec of a rendition that is handed on untouched
type AudioRendition struct {
	Name        string `json:"name"`
	Group       string `json:"group"`
	StreamIndex int    `json:"stream_index"`
	Language    string `json:"language"`
	Default     bool   `json:"default"`
	Channels    int    `json:"channels"`
	BitrateKbps int    `json:"bitrate_kbps"`
	Codec       string `json:"codec,omitempty"`
}

type SubtitleRendition struct {
	Name        string `json:"name"`
	Group       string `json:"group"`
	StreamIndex int    `json:"stream_index"`
	Language    string `json:"language"`
	Default     bool   `json:"default"`
	Forced      bool   `json:"forced"`
	Codec       string `json:"codec"`
	SourcePath  string `json:"-"`
	BurnIn      bool   `json:"burn_in"`
}

type produceState struct {
	done chan struct{}
	err  error
}

// Remux sessions put video on the source keyframe grid in videoSegTimes while audio keeps the uniform grid
type Session struct {
	ID              string
	FileID          string
	UserID          string
	InputPath       string
	Info            *MediaInfo
	Duration        float64
	SegmentDuration float64
	SegmentCount    int
	Variants        []Variant
	Audios          []AudioRendition
	Subtitles       []SubtitleRendition
	Dir             string

	Remux         bool
	videoSegTimes []float64
	burnSubtitle  *burnIn

	manager    *Manager
	ctx        context.Context
	cancel     context.CancelFunc
	gate       workgroup.Gate
	mu         sync.Mutex
	inflight   map[string]*produceState
	access     sync.Mutex
	lastAccess time.Time

	writerSlotsMu sync.Mutex
	videoSlots    int
	audioSlots    int
	writersMu     sync.Mutex
	writers       []*variantWriter
	audioWriters  []*variantWriter

	hwFailed       atomic.Bool
	decodeInSW     atomic.Bool
	burnPaceFailed atomic.Bool
	failed         atomic.Bool
	closed         atomic.Bool
	presetStep     atomic.Int32
	servedVariant  atomic.Int32

	videoLastPTS float64
	audioLastPTS float64
	audioEnd     float64
	videoSegCap  atomic.Int32
	sourceStamp  string

	switchMu        sync.Mutex
	encoderSwitches []int
}

func (s *Session) NoteServedVariant(idx int) { s.servedVariant.Store(int32(idx) + 1) }

// False until the device fetched its first picture
func (s *Session) ServedVariant() (Variant, bool) {
	idx := int(s.servedVariant.Load()) - 1
	if idx < 0 || idx >= len(s.Variants) {
		return Variant{}, false
	}
	return s.Variants[idx], true
}

// True once per session, since every retry of a client reports the same failure
func (s *Session) NoteFailure() bool { return !s.failed.Swap(true) }

// The playlists announce a discontinuity where segIdx starts a different parameter set
func (s *Session) noteEncoderSwitch(segIdx int) {
	if segIdx <= 0 {
		return
	}
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	if slices.Contains(s.encoderSwitches, segIdx) {
		return
	}
	s.encoderSwitches = append(s.encoderSwitches, segIdx)
	slices.Sort(s.encoderSwitches)
}

func (s *Session) EncoderSwitches() []int {
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	return slices.Clone(s.encoderSwitches)
}

// Only ever tightens, so two writers reporting the tail cannot widen it again
func (s *Session) capVideoSegments(segIdx int) {
	if segIdx < 1 {
		segIdx = 1
	}
	for {
		current := s.videoSegCap.Load()
		if current > 0 && current <= int32(segIdx) {
			return
		}
		if s.videoSegCap.CompareAndSwap(current, int32(segIdx)) {
			return
		}
	}
}

func (s *Session) IsClosed() bool {
	return s.closed.Load()
}

func (s *Session) Touch() {
	s.access.Lock()
	s.lastAccess = time.Now()
	s.access.Unlock()
}

func (s *Session) lastAccessAt() time.Time {
	s.access.Lock()
	defer s.access.Unlock()
	return s.lastAccess
}

func (s *Session) segmentStart(i int) float64 {
	return float64(i) * s.SegmentDuration
}

func (s *Session) segmentDur(i int) float64 {
	start := s.segmentStart(i)
	if s.Duration > 0 && start+s.SegmentDuration > s.Duration {
		d := s.Duration - start
		if d < 0 {
			d = 0
		}
		return d
	}
	return s.SegmentDuration
}

// The uniform grid cut after count segments, the last of which ends at end unless end is zero
func (s *Session) gridDurations(count int, end float64) []float64 {
	out := make([]float64, count)
	for i := range out {
		out[i] = s.segmentDur(i)
	}
	if count > 0 && count < s.SegmentCount && end > s.segmentStart(count-1) {
		out[count-1] = end - s.segmentStart(count-1)
	}
	return out
}

// Every audio rendition shares this playlist, which ends with the last audio packet rather than with the container
func (s *Session) audioSegmentCount() int {
	return segmentsUntil(s.audioLastPTS, s.SegmentDuration, s.SegmentCount)
}

func (s *Session) AudioSegmentDurations() []float64 {
	return s.gridDurations(s.audioSegmentCount(), s.audioEnd)
}

func (s *Session) uniformVideoSegmentCount() int {
	count := segmentsUntil(s.videoLastPTS, s.SegmentDuration, s.SegmentCount)
	if cap := int(s.videoSegCap.Load()); cap > 0 && cap < count {
		count = cap
	}
	return count
}

// The uniform grid up to the last video frame, whose display time ends the final segment
func (s *Session) uniformVideoDurations() []float64 {
	end := 0.0
	if s.videoLastPTS > 0 {
		end = s.videoLastPTS + s.frameDuration()
	}
	return s.gridDurations(s.uniformVideoSegmentCount(), end)
}

// Subtitles run as long as the longer of picture and sound, and never to a subtitle track's own end
func (s *Session) SubtitleSegmentDurations() []float64 {
	if s.audioSegmentCount() > s.uniformVideoSegmentCount() {
		return s.AudioSegmentDurations()
	}
	return s.uniformVideoDurations()
}

// Keyframe grid for remux sessions, else the uniform grid up to the last video frame
func (s *Session) videoSegmentCount() int {
	if s.Remux {
		return len(s.videoSegTimes)
	}
	return s.uniformVideoSegmentCount()
}

// Zero lastPTS means unknown and keeps the container grid
func segmentsUntil(lastPTS, seg float64, count int) int {
	if lastPTS <= 0 || seg <= 0 {
		return count
	}
	n := min(max(int(math.Floor(lastPTS/seg))+1, 1), count)
	return n
}

func (s *Session) frameDuration() float64 {
	if s.Info == nil {
		return 0
	}
	if pv := s.Info.PrimaryVideo(); pv != nil && pv.FrameRate > 0 {
		return 1 / pv.FrameRate
	}
	return 0
}

// Zero for a track whose packets the tail did not reach, which keeps that track on the container grid
type trackEnds struct {
	videoLastPTS float64
	audioLastPTS float64
	audioEnd     float64
	lastPTS      float64
}

// Demuxes only the tail, because the container lasts as long as its longest track and a subtitle or a shorter track must not stretch the playlists
func probeTrackEnds(ctx context.Context, ffprobePath, path string, duration, seg float64, videoIndex int, audioIndexes []int) (trackEnds, bool) {
	if duration <= 0 || seg <= 0 {
		return trackEnds{}, false
	}
	from := duration - 3*seg
	if from < 0 {
		from = 0
	}
	args := []string{
		"-v", "error",
		"-show_entries", "packet=stream_index,pts_time,duration_time",
		"-of", "compact=p=0",
		"-read_intervals", ftoa(from) + "%",
		path,
	}
	out, err := ffmpegrun.Output(ctx, ffprobeBin(ffprobePath), args, ffmpegrun.Playback)
	if err != nil {
		return trackEnds{}, false
	}
	ends := parseTrackEnds(string(out), videoIndex, audioIndexes)
	return ends, ends.videoLastPTS > 0 || ends.audioLastPTS > 0
}

// Reads ffprobe's compact packet lines, stream_index=1|pts_time=29.977|duration_time=0.023
func parseTrackEnds(out string, videoIndex int, audioIndexes []int) trackEnds {
	var ends trackEnds
	for line := range strings.SplitSeq(out, "\n") {
		index, pts, dur := -1, 0.0, 0.0
		for field := range strings.SplitSeq(strings.TrimSpace(line), "|") {
			key, value, _ := strings.Cut(field, "=")
			switch key {
			case "stream_index":
				if n, err := strconv.Atoi(value); err == nil {
					index = n
				}
			case "pts_time":
				pts = parseFloat(value)
			case "duration_time":
				dur = parseFloat(value)
			}
		}
		if pts <= 0 {
			continue
		}
		ends.lastPTS = max(ends.lastPTS, pts)
		if index == videoIndex {
			ends.videoLastPTS = max(ends.videoLastPTS, pts)
		} else if slices.Contains(audioIndexes, index) {
			ends.audioLastPTS = max(ends.audioLastPTS, pts)
			ends.audioEnd = max(ends.audioEnd, pts+dur)
		}
	}
	return ends
}

func (s *Session) videoSegStart(i int) float64 {
	if s.Remux {
		if i < 0 || i >= len(s.videoSegTimes) {
			return 0
		}
		return s.videoSegTimes[i]
	}
	return s.segmentStart(i)
}

func (s *Session) VideoSegmentDurations() []float64 {
	if !s.Remux {
		return s.uniformVideoDurations()
	}
	out := make([]float64, len(s.videoSegTimes))
	for i := range s.videoSegTimes {
		if i+1 < len(s.videoSegTimes) {
			out[i] = s.videoSegTimes[i+1] - s.videoSegTimes[i]
			continue
		}
		d := s.Duration - s.videoSegTimes[i]
		if d < 0 {
			d = 0
		}
		out[i] = d
	}
	return out
}

// Drives the variant's continuous writer to produce the segment and relaunches it on a seek
func (s *Session) EnsureVideoSegment(ctx context.Context, variantIdx, segIdx int) (string, error) {
	s.Touch()
	if variantIdx < 0 || variantIdx >= len(s.Variants) {
		return "", fmt.Errorf("invalid variant index %d", variantIdx)
	}
	if segIdx < 0 {
		return "", fmt.Errorf("invalid segment index %d", segIdx)
	}
	if segIdx >= s.videoSegmentCount() {
		return "", fmt.Errorf("video segment %d: %w", segIdx, s.pastEndError())
	}
	if s.closed.Load() {
		return "", ErrSessionClosed
	}
	s.reapIdleWriters(variantIdx, -1)
	return s.videoWriter(variantIdx).ensureSegment(ctx, segIdx)
}

// Stops siblings left behind by an ABR or audio-track switch. Kept indices are never stopped, and -1 keeps none
func (s *Session) reapIdleWriters(keepVideo, keepAudio int) {
	s.reapWriters(writerIdleTimeout, keepVideo, keepAudio, true)
}

// Request-time cleanup preserves the newest sibling of each kind while timed cleanup reclaims abandoned writers
func (s *Session) reapWriters(timeout time.Duration, keepVideo, keepAudio int, keepNewest bool) []<-chan struct{} {
	var stopped []<-chan struct{}
	s.writersMu.Lock()
	writers := append([]*variantWriter(nil), s.writers...)
	audioWriters := append([]*variantWriter(nil), s.audioWriters...)
	s.writersMu.Unlock()

	reap := func(list []*variantWriter, keep int) {
		current := mostRecentlyUsed(list)
		for i, w := range list {
			if w == nil || i == keep || (keepNewest && i == current) {
				continue
			}
			if done := w.stopIfIdle(timeout); done != nil {
				stopped = append(stopped, done)
			}
		}
	}
	reap(writers, keepVideo)
	reap(audioWriters, keepAudio)
	return stopped
}

func (s *Session) runningWriterDirs() []string {
	s.writersMu.Lock()
	writers := append(append([]*variantWriter(nil), s.writers...), s.audioWriters...)
	s.writersMu.Unlock()
	var dirs []string
	for _, w := range writers {
		if w != nil && w.isRunning() {
			dirs = append(dirs, w.dir+string(os.PathSeparator))
		}
	}
	return dirs
}

// Index of the writer a client pulled from last, or -1 when there is none
func mostRecentlyUsed(writers []*variantWriter) int {
	best, newest := -1, time.Time{}
	for i, w := range writers {
		if w == nil {
			continue
		}
		if used := w.lastUsedAt(); used.After(newest) {
			best, newest = i, used
		}
	}
	return best
}

func (s *Session) videoWriter(variantIdx int) *variantWriter {
	s.writersMu.Lock()
	defer s.writersMu.Unlock()
	if s.writers == nil {
		s.writers = make([]*variantWriter, len(s.Variants))
	}
	if s.writers[variantIdx] == nil {
		v := s.Variants[variantIdx]
		s.writers[variantIdx] = &variantWriter{
			sess:            s,
			variantIdx:      variantIdx,
			dir:             filepath.Join(s.Dir, v.Name),
			lastUse:         time.Now(),
			landingInFlight: map[int]bool{},
		}
	}
	return s.writers[variantIdx]
}

func (s *Session) audioWriter(audioIdx int) *variantWriter {
	s.writersMu.Lock()
	defer s.writersMu.Unlock()
	if s.audioWriters == nil {
		s.audioWriters = make([]*variantWriter, len(s.Audios))
	}
	if s.audioWriters[audioIdx] == nil {
		a := s.Audios[audioIdx]
		s.audioWriters[audioIdx] = &variantWriter{
			sess:            s,
			variantIdx:      audioIdx,
			audio:           &a,
			dir:             filepath.Join(s.Dir, fmt.Sprintf("a%d", audioIdx)),
			lastUse:         time.Now(),
			landingInFlight: map[int]bool{},
		}
	}
	return s.audioWriters[audioIdx]
}

func (s *Session) stopWriters() {
	s.writersMu.Lock()
	writers := append(append([]*variantWriter(nil), s.writers...), s.audioWriters...)
	s.writersMu.Unlock()
	for _, w := range writers {
		if w != nil {
			w.stop()
		}
	}
}

// Timeline-consistent with the continuous writer. Best effort, so callers fall back to the writer
func (s *Session) oneShotVideoSegment(ctx context.Context, variantIdx, segIdx int) error {
	if variantIdx < 0 || variantIdx >= len(s.Variants) {
		return fmt.Errorf("invalid variant index %d", variantIdx)
	}
	if segIdx < 0 || segIdx >= s.videoSegmentCount() {
		return fmt.Errorf("invalid segment index %d", segIdx)
	}
	v := s.Variants[variantIdx]
	dir := filepath.Join(s.Dir, v.Name)
	path := filepath.Join(dir, fmt.Sprintf("seg-%d.ts", segIdx))
	if fileNonEmpty(path) {
		return nil
	}
	key := fmt.Sprintf("oneshot:%s/%d", v.Name, segIdx)
	return s.produce(ctx, key, func(runCtx context.Context) error {
		return s.encodeOneShotVideo(runCtx, v, segIdx, dir, path)
	})
}

// The one answer both launchers ask, so a writer and a one-shot cannot disagree
func (s *Session) hardwareAllowed() bool {
	if s.hwFailed.Load() {
		return false
	}
	return s.burnSubtitle == nil || !s.burnPaceFailed.Load()
}

// Throughput verdict rather than a hardware failure, so other sessions keep their hardware encoding
func (s *Session) noteBurnPaceFailure(segIdx int) bool {
	if s.burnPaceFailed.Swap(true) {
		return false
	}
	s.noteEncoderSwitch(segIdx)
	logbuffer.Logf("warn", "transcode", "GPU subtitle composition is not keeping up for session %s at segment %d, falling back to software burn-in at preset %s", s.ID, segIdx, s.softwarePreset())
	return true
}

// Empty while the GPU is trusted to decode the source, and the format to upload once it refused
func (s *Session) uploadFormat() string {
	v := s.Info.PrimaryVideo()
	if !s.decodeInSW.Load() && !s.manager.refusesDecode(v) {
		return ""
	}
	return uploadFormat(v)
}

// Refusing to decode keeps the GPU for the encode. Every other failure makes libx264 take over at segIdx, and each step is logged once
func (s *Session) noteHWFailure(segIdx int, cause error, args []string, upload string) {
	if upload == "" && decodeRefused(cause) {
		if !s.decodeInSW.Swap(true) {
			s.manager.noteDecodeRefusal(s.Info.PrimaryVideo(), cause)
			logbuffer.Logf("info", "transcode", "The GPU cannot decode the source of session %s, decoding on the CPU and encoding on the GPU", s.ID)
		}
		return
	}
	if s.hwFailed.Swap(true) {
		return
	}
	s.noteEncoderSwitch(segIdx)
	// Logs the reason and the full command, or a lost GPU goes unnoticed
	reason := "no error was reported"
	if cause != nil {
		reason = cause.Error()
	}
	logbuffer.Logf("warn", "transcode", "Hardware encoding failed for session %s at segment %d, falling back to libx264 at preset %s. %s. The command was ffmpeg %s", s.ID, segIdx, s.softwarePreset(), reason, strings.Join(args, " "))
}

// No frame at the seek position means the segment lies past the track end. A broken hardware pipeline writes the same lines, so its own complaint decides first
func inputExhausted(err error) bool {
	if err == nil || hardwarePipelineFailed(err) || decodeRefused(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Could not open encoder before EOF") || strings.Contains(msg, "Nothing was written into output file")
}

// Short files never blame an external library, so these lines mean the GPU gave up, not the end of the track
var hardwarePipelineErrors = []string{
	"Generic error in an external library",
	"OpenEncodeSessionEx failed",
	"No capable devices found",
	"Cannot load libnvidia-encode",
	"Cannot load nvEncodeAPI64.dll",
	"Cannot load nvcuda.dll",
	"Cannot init CUDA",
	"Device creation failed",
	"No NVENC capable devices found",
}

// ffmpeg repeats this line for every packet and only exits at the end of the input, so it has to be stopped
const noHWDecoderLine = "doesn't support hardware accelerated"

// Frames the GPU could not decode reach a filter that takes only GPU frames
var decodeRefusedLines = []string{
	noHWDecoderLine,
	"hwaccel initialisation returned error",
	"Error reinitializing filters",
}

func decodeRefused(err error) bool {
	return err != nil && slices.ContainsFunc(decodeRefusedLines, func(line string) bool { return strings.Contains(err.Error(), line) })
}

// Only a missing decoder is remembered for the process, since the other lines can also come from a GPU that is short of memory
func (m *Manager) noteDecodeRefusal(v *Stream, cause error) {
	if v != nil && strings.Contains(cause.Error(), noHWDecoderLine) {
		m.noDecoder.Store(v.CodecName+"/"+v.PixFmt, true)
	}
}

func (m *Manager) refusesDecode(v *Stream) bool {
	if v == nil {
		return false
	}
	_, refused := m.noDecoder.Load(v.CodecName + "/" + v.PixFmt)
	return refused
}

func hardwarePipelineFailed(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, line := range hardwarePipelineErrors {
		if strings.Contains(msg, line) {
			return true
		}
	}
	return false
}

// The admin's choice minus whatever the pace watcher had to give up
func (s *Session) softwarePreset() string {
	return stepPreset(s.manager.softwarePreset(), int(s.presetStep.Load()))
}

// The faster preset takes over at segIdx, and false means nothing was left to trade
func (s *Session) degradePreset(segIdx int) bool {
	current := s.softwarePreset()
	if atFastestPreset(current) {
		return false
	}
	s.presetStep.Add(1)
	s.noteEncoderSwitch(segIdx)
	logbuffer.Logf("info", "transcode", "The software encoder is not keeping up, dropping the preset from %s to %s for session %s at segment %d", current, s.softwarePreset(), s.ID, segIdx)
	return true
}

func burnInFor(info *MediaInfo, index *int) *burnIn {
	if index == nil || info == nil {
		return nil
	}
	for _, st := range info.SubtitleStreams() {
		if st.Index == *index && IsBitmapSubtitle(st.CodecName) {
			burn := &burnIn{StreamIndex: st.Index}
			if video := info.PrimaryVideo(); video != nil {
				switch video.ColorSpace {
				case "bt709", "smpte170m", "bt470bg", "smpte240m":
					burn.Matrix = video.ColorSpace
				case "bt2020nc", "bt2020c":
					burn.Matrix = "bt2020"
				}
				if video.ColorRange == "pc" {
					burn.Range = "pc"
				}
			}
			return burn
		}
	}
	return nil
}

func (s *Session) sourceHDR() hdrInfo {
	return hdrFromStream(s.Info.PrimaryVideo())
}

func (s *Session) encodeOneShotVideo(ctx context.Context, v Variant, segIdx int, dir, finalPath string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	start := s.segmentStart(segIdx)
	end := start + s.segmentDur(segIdx)
	seg := s.SegmentDuration
	fps := 0.0
	if pv := s.Info.PrimaryVideo(); pv != nil {
		fps = pv.FrameRate
	}
	if fps <= 0 {
		fps = 24
	}
	tmp := finalPath + ".tmp"

	hdr := s.sourceHDR()
	caps := s.manager.Capabilities()
	var err error
	for {
		plan := planVideoEncode(caps, s.softwarePreset(), v.Height, v.BitrateKbps, s.hardwareAllowed(), hdr, s.burnSubtitle, s.uploadFormat())
		args := plan.segmentArgs(s.InputPath, tmp, start, end, seg, fps, s.manager.ffmpegThreads)
		err = s.manager.runFFmpeg(ctx, args, plan.guard())
		// Cancelled context means the caller gave up and an empty tail means no segment, neither is the GPU refusing
		if err == nil || !plan.hardware || ctx.Err() != nil || errors.Is(err, ffmpegrun.ErrBusy) || inputExhausted(err) || storageFull(err) {
			break
		}
		s.noteHWFailure(segIdx, err, args, plan.upload)
	}
	if err != nil {
		if inputExhausted(err) {
			s.capVideoSegments(segIdx)
		}
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, finalPath)
}

func (s *Session) EnsureAudioSegment(ctx context.Context, audioIdx, segIdx int) (string, error) {
	s.Touch()
	if audioIdx < 0 || audioIdx >= len(s.Audios) {
		return "", fmt.Errorf("invalid audio index %d", audioIdx)
	}
	if segIdx < 0 {
		return "", fmt.Errorf("invalid segment index %d", segIdx)
	}
	if segIdx >= s.audioSegmentCount() {
		return "", fmt.Errorf("audio segment %d: %w", segIdx, ErrSegmentPastEnd)
	}
	if at, damaged := s.damagedAt(); damaged && s.segmentStart(segIdx) >= at {
		return "", fmt.Errorf("audio segment %d: %w", segIdx, s.pastEndError())
	}
	if s.closed.Load() {
		return "", ErrSessionClosed
	}
	s.reapIdleWriters(-1, audioIdx)
	return s.audioWriter(audioIdx).ensureSegment(ctx, segIdx)
}

func (s *Session) EnsureSubtitle(ctx context.Context, subIdx int) (string, error) {
	s.Touch()
	if subIdx < 0 || subIdx >= len(s.Subtitles) {
		return "", fmt.Errorf("invalid subtitle index %d", subIdx)
	}
	sub := s.Subtitles[subIdx]
	if sub.BurnIn {
		return "", fmt.Errorf("subtitle %d is a bitmap track and is burned into the video", subIdx)
	}
	path := filepath.Join(s.Dir, fmt.Sprintf("s%d.vtt", subIdx))
	if fileNonEmpty(path) {
		return path, nil
	}
	if err := s.manager.subtitleBackoff(s.InputPath, sub); err != nil {
		return "", err
	}
	key := fmt.Sprintf("s%d", subIdx)
	err := s.produce(ctx, key, func(runCtx context.Context) error {
		if fileNonEmpty(path) {
			return nil
		}
		err := s.extractSubtitle(runCtx, sub, path)
		if err != nil && runCtx.Err() == nil && !errors.Is(err, ffmpegrun.ErrBusy) {
			s.manager.markSubtitleFailed(s.InputPath, sub)
		}
		return err
	})
	if err != nil {
		return "", s.manager.subtitleFailure(s.InputPath, sub, err)
	}
	return path, nil
}

// Generous because the work queues for an ffmpeg slot before it starts
const produceTimeout = 10 * time.Minute

// Callers that give up leave the work running, since the others still want it
func (s *Session) produce(ctx context.Context, key string, fn func(context.Context) error) error {
	// The gate, not the flag, is what keeps a write out of a directory that is about to be removed
	if !s.gate.Enter() {
		return ErrSessionClosed
	}
	s.mu.Lock()
	st, leading := s.inflight[key], false
	if st == nil {
		st = &produceState{done: make(chan struct{})}
		s.inflight[key] = st
		leading = true
	}
	s.mu.Unlock()
	if leading {
		// The producer takes over this caller's gate registration, because it outlives the request that started it
		go s.runProducer(produceDeadline(ctx), key, st, fn)
	} else {
		defer s.gate.Leave()
	}

	select {
	case <-st.done:
		return st.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The leading caller's deadline, since that is what the work was sized for, else the ceiling
func produceDeadline(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(produceTimeout)
}

// Runs under the session's own context, so a client that seeks away cannot fail the viewers waiting on the same file
func (s *Session) runProducer(deadline time.Time, key string, st *produceState, fn func(context.Context) error) {
	defer s.gate.Leave()
	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	// Waiters are released even if fn panics, or the inflight key would wedge for good
	defer func() {
		if r := recover(); r != nil {
			st.err = fmt.Errorf("panic while producing %s: %v", key, r)
		}
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		close(st.done)
	}()
	st.err = fn(ctx)
}

func (s *Session) extractSubtitle(ctx context.Context, sub SubtitleRendition, finalPath string) error {
	tmp := finalPath + ".tmp"
	if err := s.manager.runFFmpeg(ctx, subtitleVTTArgs(s.InputPath, sub, tmp), ffmpegrun.Guard{}); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, finalPath)
}

type ladderRung struct {
	h, kbps int
}

// Highest first. Offline renders walk the same table, so a download and a stream of the same size agree
var variantLadder = []ladderRung{
	{2160, 18000},
	{1080, 6000},
	{720, 3000},
	{480, 1500},
	{360, 800},
}

// Width the ffmpeg scaler picks for a given height, the nearest even value, so the playlist declares what the encoder writes
func scaledWidth(srcW, srcH, h int) int {
	w := (h*srcW + srcH) / (srcH * 2) * 2
	if w <= 0 {
		return h * 16 / 9
	}
	return w
}

// Rungs name the short side, so a portrait source gets the heights that give it their width. Its own size comes first when it lies between two rungs
func ladderFor(srcW, srcH int) []ladderRung {
	if srcW <= 0 || srcW >= srcH {
		return variantLadder
	}
	var rungs []ladderRung
	for i, rung := range variantLadder {
		if rung.h > srcW {
			continue
		}
		if len(rungs) == 0 && rung.h < srcW && rung.h < 1080 {
			rungs = append(rungs, ladderRung{srcH &^ 1, variantLadder[i-1].kbps})
		}
		rungs = append(rungs, ladderRung{cappedHeight(srcW, srcH, rung.h), rung.kbps})
	}
	return rungs
}

// Even height of the picture once its quality is held to maxHeight, where zero is no limit
func cappedHeight(srcW, srcH, maxHeight int) int {
	quality := srcH
	if srcW > 0 {
		quality = min(srcW, srcH)
	}
	if maxHeight <= 0 || maxHeight >= quality {
		return srcH
	}
	return (maxHeight*srcH + quality) / (quality * 2) * 2
}

// Rate of the rung a wide source fills by width alone, zero for any other. Cropped encodes get five percent of width
func scopeKbps(srcW, srcH int) int {
	if srcH < variantLadder[len(variantLadder)-1].h {
		return 0
	}
	for _, rung := range variantLadder {
		if srcH >= rung.h {
			return 0
		}
		if srcW*100 >= scaledWidth(16, 9, rung.h)*95 {
			return rung.kbps
		}
	}
	return 0
}

func buildVariants(video *Stream, srcBitrate, maxHeight, maxKbps int) []Variant {
	srcW, srcH, codec := 0, 0, ""
	fps := 0.0
	if video != nil {
		srcW, srcH, codec = video.Width, video.Height, video.CodecName
		fps = video.FrameRate
	}
	if srcH <= 0 {
		srcH = 1080
	}
	if srcW <= 0 {
		srcW = srcH * 16 / 9
	}
	cap := cappedHeight(srcW, srcH, maxHeight)

	// Only an H.264 source caps the rungs, since re-encoding HEVC to H.264 needs more bitrate for equal quality
	srcKbps := 0
	if isH264(codec) && srcBitrate > 0 {
		srcKbps = srcBitrate / 1000
	}

	rungs := ladderFor(srcW, srcH)
	// Scope sources keep a top rung at their own size, since the next ladder height would shrink a full-width picture
	if kbps := scopeKbps(srcW, srcH); kbps > 0 && cap == srcH {
		rungs = append([]ladderRung{{srcH &^ 1, kbps}}, rungs...)
	}

	var variants []Variant
	idx := 0
	for _, rung := range rungs {
		if rung.h > cap {
			continue
		}
		h := rung.h
		w := scaledWidth(srcW, srcH, h)
		kbps := rung.kbps
		if srcKbps > 0 && kbps > srcKbps {
			kbps = srcKbps
		}
		if maxKbps > 0 && kbps > maxKbps {
			kbps = maxKbps
		}
		variants = append(variants, Variant{
			Name:        fmt.Sprintf("v%d", idx),
			Width:       w,
			Height:      h,
			BitrateKbps: kbps,
			Codecs:      h264CodecTag(w, h, fps),
		})
		idx++
	}

	if len(variants) == 0 {
		h := cap
		w := scaledWidth(srcW, srcH, h)
		kbps := 2500
		if maxKbps > 0 && kbps > maxKbps {
			kbps = maxKbps
		}
		variants = append(variants, Variant{
			Name:        "v0",
			Width:       w,
			Height:      h,
			BitrateKbps: kbps,
			Codecs:      h264CodecTag(w, h, fps),
		})
	}
	return variants
}

// Declares the source's actual profile and level instead of an encode target
func remuxVariant(video *Stream, srcBitrate int) Variant {
	kbps := srcBitrate / 1000
	if kbps <= 0 {
		kbps = 4000
	}
	w, h := video.Width, video.Height
	if h <= 0 {
		h = 1080
	}
	if w <= 0 {
		w = h * 16 / 9
	}
	return Variant{
		Name:        "v0",
		Width:       w,
		Height:      h,
		BitrateKbps: kbps,
		Codecs:      h264ProbedCodecTag(video),
	}
}

// Unknown levels fall back to the computed minimum
func h264ProbedCodecTag(v *Stream) string {
	if v.Level <= 0 {
		return h264CodecTag(v.Width, v.Height, v.FrameRate)
	}
	prof := "6400"
	switch strings.ToLower(strings.TrimSpace(v.Profile)) {
	case "main":
		prof = "4d40"
	case "baseline", "constrained baseline":
		prof = "42c0"
	}
	return fmt.Sprintf("avc1.%s%02x", prof, v.Level)
}

// High-profile H.264 at the minimum level that fits resolution and frame rate per Table A-1, never below 4.0
func h264CodecTag(width, height int, fps float64) string {
	if fps <= 0 {
		fps = 30
	}
	mbs := ((width + 15) / 16) * ((height + 15) / 16)
	mbRate := float64(mbs) * fps
	levels := []struct {
		code    int
		maxFS   int
		maxRate float64
	}{
		{0x28, 8192, 245760},
		{0x2a, 8704, 522240},
		{0x32, 22080, 589824},
		{0x33, 36864, 983040},
		{0x34, 36864, 2073600},
	}
	for _, l := range levels {
		if mbs <= l.maxFS && mbRate <= l.maxRate {
			return fmt.Sprintf("avc1.6400%02x", l.code)
		}
	}
	return "avc1.640034"
}

func isH264(codec string) bool {
	switch strings.ToLower(codec) {
	case "h264", "avc1", "avc":
		return true
	}
	return false
}

var channelLayoutTitle = regexp.MustCompile(`(?i)^(stereo|surround|5\.1|7\.1|dolby|aac|ac-?3|dts|pcm|mono)`)

func isChannelLayoutTitle(title string) bool {
	return channelLayoutTitle.MatchString(strings.TrimSpace(title))
}

// Declared for a copied rendition whose stream states no rate, the highest rate AC-3 allows
const copiedAudioFallbackKbps = 640

// In probe order, with preferredStreamIndex as the default. copyCodec passes every stream on untouched
func buildAudioRenditions(info *MediaInfo, preferredStreamIndex *int, copyCodec string) []AudioRendition {
	streams := info.AudioStreams()
	out := make([]AudioRendition, 0, len(streams))
	hasDefault := false
	for _, st := range streams {
		if st.Default {
			hasDefault = true
		}
	}
	for i, st := range streams {
		lang := st.Language
		if lang == "" {
			lang = "und"
		}
		name := st.Title
		if name == "" || isChannelLayoutTitle(name) {
			name = languageName(lang)
			if st.Channels >= 6 {
				name += " 5.1"
			}
			if name == "" {
				name = fmt.Sprintf("Audio %d", i+1)
			}
		}
		def := st.Default || (!hasDefault && i == 0)
		channels, bitrate := audioRenditionLayout(st.Channels)
		if copyCodec != "" {
			channels, bitrate = st.Channels, st.BitRate/1000
			if bitrate <= 0 {
				bitrate = copiedAudioFallbackKbps
			}
		}
		out = append(out, AudioRendition{
			Name:        name,
			Group:       "aud",
			StreamIndex: st.Index,
			Language:    lang,
			Default:     def,
			Channels:    channels,
			BitrateKbps: bitrate,
			Codec:       copyCodec,
		})
	}
	// HLS allows one DEFAULT=YES per media group, while files marking every stream default are common
	sel := -1
	if preferredStreamIndex != nil {
		sel = indexOfStream(out, *preferredStreamIndex)
	}
	if sel < 0 {
		for i := range out {
			if out[i].Default {
				sel = i
				break
			}
		}
	}
	for i := range out {
		out[i].Default = i == sel
	}
	return out
}

func indexOfStream(renditions []AudioRendition, streamIndex int) int {
	for i := range renditions {
		if renditions[i].StreamIndex == streamIndex {
			return i
		}
	}
	return -1
}

const aacCodecTag = "mp4a.40.2"

// Declares the video target plus the heaviest audio rendition the player may pick
func declareAudio(variants []Variant, audios []AudioRendition) {
	_, audioKbps := audioRenditionLayout(0)
	tag := aacCodecTag
	for _, audio := range audios {
		audioKbps = max(audioKbps, audio.BitrateKbps)
		if copied := hlsCopyAudioTags[audio.Codec]; copied != "" {
			tag = copied
		}
	}
	for i := range variants {
		variants[i].Bandwidth = (variants[i].BitrateKbps + audioKbps) * 1000
		variants[i].Codecs += "," + tag
	}
}

// Surround is capped at 5.1 with a bitrate to match, everything else goes stereo
func audioRenditionLayout(sourceChannels int) (channels, bitrateKbps int) {
	switch {
	case sourceChannels > 6:
		return 6, 384
	case sourceChannels > 2:
		return sourceChannels, 384
	default:
		return 2, 160
	}
}

// Embedded text streams first, then sidecars. Track numbers on the wire are positions in this list
func BuildSubtitleRenditions(info *MediaInfo, videoPath string) []SubtitleRendition {
	out := append(embeddedSubtitleRenditions(info), DiscoverSidecarSubtitles(videoPath)...)
	// The subs group obeys the same one-default rule as the audio group above
	seenDefault := false
	for i := range out {
		if out[i].Default && seenDefault {
			out[i].Default = false
			continue
		}
		seenDefault = seenDefault || out[i].Default
	}
	return out
}

// Bitmap formats such as PGS and VobSub cannot become WebVTT, so they are offered with BurnIn set
func embeddedSubtitleRenditions(info *MediaInfo) []SubtitleRendition {
	streams := info.SubtitleStreams()
	out := make([]SubtitleRendition, 0, len(streams))
	for i, st := range streams {
		burn := IsBitmapSubtitle(st.CodecName)
		if !burn && !isTextSubtitle(st.CodecName) {
			continue
		}
		lang := st.Language
		if lang == "" {
			lang = "und"
		}
		name := st.Title
		if name == "" || isChannelLayoutTitle(name) {
			name = languageName(lang)
			if name == "" {
				name = fmt.Sprintf("Subtitle %d", i+1)
			}
		}
		out = append(out, SubtitleRendition{
			Name:        name,
			Group:       "subs",
			StreamIndex: st.Index,
			Language:    lang,
			Default:     st.Default,
			Forced:      st.Forced,
			Codec:       st.CodecName,
			BurnIn:      burn,
		})
	}
	return out
}

type sidecarCacheEntry struct {
	dirMtime int64
	subs     []SubtitleRendition
}

const sidecarCacheLimit = 256

var sidecarCache = newMemoCache[string, sidecarCacheEntry](sidecarCacheLimit)

// Memoized per video and validated by the directory's mtime
func DiscoverSidecarSubtitles(videoPath string) []SubtitleRendition {
	dirInfo, statErr := os.Stat(filepath.Dir(videoPath))
	if statErr == nil {
		mtime := dirInfo.ModTime().UnixNano()
		if e, ok := sidecarCache.get(videoPath, func(e sidecarCacheEntry) bool {
			return e.dirMtime == mtime
		}); ok {
			return e.subs
		}
	}
	subs := scanSidecarSubtitles(videoPath)
	if statErr == nil {
		sidecarCache.put(videoPath, sidecarCacheEntry{
			dirMtime: dirInfo.ModTime().UnixNano(),
			subs:     subs,
		})
	}
	return subs
}

func scanSidecarSubtitles(videoPath string) []SubtitleRendition {
	entries, err := os.ReadDir(filepath.Dir(videoPath))
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return SidecarSubtitlesAmong(videoPath, names)
}

// The rest of a subtitle's name behind the video's. Alien.mkv takes Alien.en.srt and never Aliens.srt or what Alien Covenant.mkv holds
func sidecarSuffix(stem, videoBase string, videoBases []string) (string, bool) {
	rest, ok := strings.CutPrefix(stem, videoBase)
	if !ok {
		return "", false
	}
	for _, other := range videoBases {
		if len(other) > len(videoBase) && strings.HasPrefix(stem, other) && strings.HasPrefix(other, videoBase) {
			if _, closer := sidecarSuffix(stem, other, nil); closer {
				return "", false
			}
		}
	}
	if rest == "" {
		return "", true
	}
	first, _ := utf8.DecodeRuneInString(rest)
	if !unicode.IsLetter(first) && !unicode.IsDigit(first) {
		return strings.TrimPrefix(rest, "."), true
	}
	last, _ := utf8.DecodeLastRuneInString(videoBase)
	token, _, _ := strings.Cut(rest, ".")
	_, known := parseLang(token)
	return rest, known && !unicode.IsLetter(last)
}

// Takes the directory's names so the scanner can list each directory once for every video in it
func SidecarSubtitlesAmong(videoPath string, names []string) []SubtitleRendition {
	dir := filepath.Dir(videoPath)
	videoBase := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))

	var videoBases []string
	for _, name := range names {
		if mediatype.IsVideoFile(name) {
			videoBases = append(videoBases, strings.TrimSuffix(name, filepath.Ext(name)))
		}
	}

	var out []SubtitleRendition
	for _, name := range names {
		ext := strings.ToLower(filepath.Ext(name))
		if !mediatype.IsSubtitleFile(name) {
			continue
		}
		suffix, ok := sidecarSuffix(strings.TrimSuffix(name, filepath.Ext(name)), videoBase, videoBases)
		if !ok {
			continue
		}
		lang := "und"
		forced := false
		var sdh bool
		if suffix != "" {
			for tok := range strings.SplitSeq(suffix, ".") {
				lt := strings.ToLower(tok)
				switch lt {
				case "forced":
					forced = true
				case "sdh", "cc", "hi":
					sdh = true
				default:
					if lang == "und" && lt != "" {
						lang = lt
					}
				}
			}
		}
		label := languageName(lang)
		if label == "" {
			label = "Subtitle"
		}
		if forced {
			label += " (Forced)"
		}
		if sdh {
			label += " (SDH)"
		}
		out = append(out, SubtitleRendition{
			Name:        label,
			Group:       "subs",
			StreamIndex: 0,
			Language:    lang,
			Forced:      forced,
			Codec:       strings.TrimPrefix(ext, "."),
			SourcePath:  filepath.Join(dir, name),
		})
	}
	return out
}

// Image formats carry pictures, so the API and the rendition builder both leave them out
func IsTextSubtitle(codec string) bool {
	return isTextSubtitle(codec)
}

// The four bitmap subtitle formats ffmpeg knows, which a player only receives burned into the video
func IsBitmapSubtitle(codec string) bool {
	switch strings.ToLower(codec) {
	case "dvd_subtitle", "dvb_subtitle", "xsub", "hdmv_pgs_subtitle":
		return true
	default:
		return false
	}
}

func isTextSubtitle(codec string) bool {
	switch strings.ToLower(codec) {
	case "subrip", "srt", "ass", "ssa", "mov_text", "webvtt", "text", "eia_608", "subviewer":
		return true
	default:
		return false
	}
}

func (m *Manager) runFFmpeg(ctx context.Context, args []string, guard ffmpegrun.Guard) error {
	release, err := m.acquireFFmpegSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	return ffmpegrun.RunGuarded(ctx, m.cfg.FFmpegPath, args, ffmpegrun.Playback, guard)
}

// In memory, since direct play has no session dir to cache an artifact under
func (m *Manager) ExtractSubtitleVTT(ctx context.Context, videoPath string, sub SubtitleRendition) ([]byte, error) {
	if err := m.subtitleBackoff(videoPath, sub); err != nil {
		return nil, err
	}
	release, err := m.acquireFFmpegSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	out, err := ffmpegrun.Output(ctx, m.cfg.FFmpegPath, subtitleVTTArgs(videoPath, sub, "pipe:1"), ffmpegrun.Playback)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, ffmpegrun.ErrBusy) {
			m.markSubtitleFailed(videoPath, sub)
		}
		return nil, m.subtitleFailure(videoPath, sub, err)
	}
	return out, nil
}

// Tracks ffmpeg cannot convert fail the same way every time, and every viewer of the title asks
const subtitleFailBackoff = 30 * time.Minute

// Wrapped in a SubtitleFailure while the back-off after a failed extraction holds
var ErrSubtitleBackoff = errors.New("subtitle extraction failed recently")

// RetryAfter is what is left of the back-off, and zero where no marker was written
type SubtitleFailure struct {
	RetryAfter time.Duration
	Err        error
}

func (e *SubtitleFailure) Error() string { return e.Err.Error() }

func (e *SubtitleFailure) Unwrap() error { return e.Err }

func subtitleFailDir(cacheDir string) string {
	return filepath.Join(cacheDir, "subtitle-failures")
}

// Named after the source and the stream so the HLS and direct-play paths share one back-off per track
func (m *Manager) subtitleFailPath(videoPath string, sub SubtitleRendition) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", videoPath, sub.SourcePath, sub.StreamIndex))
	return filepath.Join(subtitleFailDir(m.cfg.CacheDir), hex.EncodeToString(sum[:8])+".failed")
}

func (m *Manager) subtitleBackoff(videoPath string, sub SubtitleRendition) error {
	if retry := retryAfterMarker(m.subtitleFailPath(videoPath, sub), subtitleFailBackoff); retry > 0 {
		return &SubtitleFailure{RetryAfter: retry, Err: ErrSubtitleBackoff}
	}
	return nil
}

func (m *Manager) markSubtitleFailed(videoPath string, sub SubtitleRendition) {
	dir := subtitleFailDir(m.cfg.CacheDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logbuffer.Log("error", "transcode", fsdiag.WriteError("create the subtitle failure directory", dir, err))
		return
	}
	path := m.subtitleFailPath(videoPath, sub)
	if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
		logbuffer.Log("error", "transcode", fsdiag.WriteError("write the subtitle failure marker", path, err))
	}
}

func (m *Manager) subtitleFailure(videoPath string, sub SubtitleRendition, err error) error {
	retry := retryAfterMarker(m.subtitleFailPath(videoPath, sub), subtitleFailBackoff)
	return &SubtitleFailure{RetryAfter: retry, Err: err}
}

func (m *Manager) acquireFFmpegSlot(ctx context.Context) (func(), error) {
	if m.ffmpegSlots == nil {
		return func() {}, nil
	}
	select {
	case m.ffmpegSlots <- struct{}{}:
		return func() { <-m.ffmpegSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func ftoa(f float64) string {
	return strconv.FormatFloat(f, 'f', 3, 64)
}

func fileNonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}
