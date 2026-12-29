// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Seek-preview sheets for the player's scrub bar, stored per media file with manifest.json written last so its presence means ready

package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

const (
	// Seconds between thumbnails unless the admin asks for the denser option
	TrickplayInterval     = 10
	trickplayWidth        = 320
	trickplayColumns      = 5
	trickplayRows         = 5
	trickplayBatchSeconds = 60
	maxPendingTrickplay   = 64
	// Files the pregen sweep may generate at once, beside the one lane a viewer's own file takes
	MaxPregenWorkers = 4
)

// One batch reads a minute of the source, so running far longer means a hung mount or a stuck decoder
var trickplayBatchTimeout = 10 * time.Minute

// Viewers whose file waits longer than this for the lane have long stopped scrubbing
const trickplayViewerWait = 30 * time.Minute

// Directories without a manifest untouched this long belong to a run that ended without cleaning up
const abandonedTrickplayAge = 24 * time.Hour

// Denser intervals cost storage and no decoding, since only keyframes are read either way
func ValidTrickplayInterval(seconds int) bool {
	return seconds == 5 || seconds == TrickplayInterval
}

// Cell n shows the film at n times Interval seconds. Published names the generation and goes into every sheet URL, so clients cache sheets forever
type TrickplayManifest struct {
	Interval        int   `json:"interval"`
	Count           int   `json:"count"`
	Width           int   `json:"width"`
	Height          int   `json:"height"`
	Columns         int   `json:"columns"`
	Rows            int   `json:"rows"`
	Published       int64 `json:"published"`
	SourceSize      int64 `json:"source_size"`
	SourceMTimeNano int64 `json:"source_mtime_nano"`
}

type trickplayState struct {
	mu         sync.Mutex
	running    map[string]bool
	viewerLane chan struct{}
}

// Viewers take turns on a lane of their own, so background runs never make one wait
var trickplay = &trickplayState{
	running:    map[string]bool{},
	viewerLane: make(chan struct{}, 1),
}

func init() {
	ffmpegrun.ConfigurePreviewLimit(MaxPregenWorkers + 1)
}

func TrickplayDir(baseDir, fileID string) string {
	return filepath.Join(baseDir, "trickplay", fileID)
}

// With an inputPath a changed source invalidates the set, and "" skips that check
func TrickplayReady(baseDir, fileID, inputPath string) (*TrickplayManifest, bool) {
	m, err := readTrickplayManifest(filepath.Join(TrickplayDir(baseDir, fileID), "manifest.json"))
	if err != nil {
		return nil, false
	}
	if inputPath != "" && !m.matchesSource(inputPath) {
		return m, false
	}
	return m, true
}

func readTrickplayManifest(path string) (*TrickplayManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m TrickplayManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Interval < 1 || m.Interval > 60 || m.Count < 1 || m.Count > 1000000 || m.Published <= 0 ||
		m.Width < 1 || m.Width > trickplayWidth || m.Height < 1 || m.Height > trickplayWidth ||
		m.Columns < 1 || m.Columns > 10 || m.Rows < 1 || m.Rows > 10 {
		return nil, errors.New("invalid trickplay manifest")
	}
	return &m, nil
}

func (m *TrickplayManifest) matchesSource(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() == m.SourceSize && info.ModTime().UnixNano() == m.SourceMTimeNano
}

func (m *TrickplayManifest) SheetCount() int {
	return (m.Count + m.Columns*m.Rows - 1) / (m.Columns * m.Rows)
}

// The sheet a one-based index names, or "" for an index the set does not have
func (m *TrickplayManifest) SheetPath(baseDir, fileID string, index int) string {
	if index < 1 || index > m.SheetCount() {
		return ""
	}
	return filepath.Join(TrickplayDir(baseDir, fileID), trickplaySheetName(index))
}

func trickplaySheetName(index int) string {
	return fmt.Sprintf("%05d.jpg", index)
}

// Keeps a file that cannot be decoded from being tried on every playback
func trickplayFailedRecently(baseDir, fileID string) bool {
	return retryAfterMarker(filepath.Join(TrickplayDir(baseDir, fileID), "failed"), trickplayFailBackoff) > 0
}

func markTrickplayFailed(baseDir, fileID string) {
	dir := TrickplayDir(baseDir, fileID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = atomicfile.WriteFile(filepath.Join(dir, "failed"), []byte("1"), 0o644)
}

const trickplayFailBackoff = 24 * time.Hour

// Clean exit without a single tile happens on a source ffmpeg can open but not decode
var errNoThumbnails = errors.New("trickplay produced no thumbnails")
var errTrickplaySourceChanged = errors.New("trickplay source changed during generation")

// The background run stopped for a viewer, which does not count as a failure
var ErrTrickplayPreempted = errors.New("trickplay generation gave way to playback")

// Another run owns the file right now, or too many files are waiting. Nothing was generated or marked
var ErrTrickplayBusy = errors.New("trickplay generation for this file cannot start yet")

// Runs on the viewer lane and reports whether a run started. ctx bounds the work at shutdown, so pass a server-lifetime one
func EnsureTrickplay(ctx context.Context, ffmpegPath, baseDir, fileID, inputPath string, duration float64, interval int, published func(bytes int64)) bool {
	if !trickplayWanted(baseDir, fileID, inputPath, duration) {
		return false
	}
	// Claiming before spawning leaves a burst of stream starts for one file with one goroutine
	release, ok := claimTrickplay(fileID)
	if !ok {
		return false
	}
	if !renderGate.Enter() {
		release()
		return false
	}
	go func() {
		defer renderGate.Leave()
		wait, cancel := context.WithTimeout(ctx, trickplayViewerWait)
		select {
		case trickplay.viewerLane <- struct{}{}:
			cancel()
		case <-wait.Done():
			cancel()
			release()
			return
		}
		defer func() { <-trickplay.viewerLane }()
		if _, err := generateClaimed(ctx, ffmpegPath, baseDir, fileID, inputPath, duration, interval, release, ffmpegrun.Preview, nil, published); err != nil && ctx.Err() == nil {
			logbuffer.Logf("warn", "transcode", "Trickplay generation failed for %s: %v", fileID, err)
		}
	}()
	return true
}

// hold runs before every batch and may wait there, keeping the tiles so far. generated is false with a nil error when nothing was needed
func GenerateTrickplaySync(ctx context.Context, ffmpegPath, baseDir, fileID, inputPath string, duration float64, interval int, class ffmpegrun.WorkClass, hold func(context.Context) error, published func(bytes int64)) (bool, error) {
	if !trickplayWanted(baseDir, fileID, inputPath, duration) {
		return false, nil
	}
	release, ok := claimTrickplay(fileID)
	if !ok {
		return false, ErrTrickplayBusy
	}
	return generateClaimed(ctx, ffmpegPath, baseDir, fileID, inputPath, duration, interval, release, class, hold, published)
}

func trickplayWanted(baseDir, fileID, inputPath string, duration float64) bool {
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return false
	}
	if fileID == "" || inputPath == "" || strings.TrimSpace(baseDir) == "" {
		return false
	}
	if _, ok := TrickplayReady(baseDir, fileID, inputPath); ok {
		return false
	}
	return !trickplayFailedRecently(baseDir, fileID)
}

// Whoever holds the claim must call the release function
func claimTrickplay(fileID string) (func(), bool) {
	trickplay.mu.Lock()
	defer trickplay.mu.Unlock()
	if trickplay.running[fileID] || len(trickplay.running) >= maxPendingTrickplay {
		return nil, false
	}
	trickplay.running[fileID] = true
	return func() {
		trickplay.mu.Lock()
		delete(trickplay.running, fileID)
		trickplay.mu.Unlock()
	}, true
}

// The published set is reported after the claim is released, since the cap enforced on that report may remove the set itself
func generateClaimed(ctx context.Context, ffmpegPath, baseDir, fileID, inputPath string, duration float64, interval int, release func(), class ffmpegrun.WorkClass, hold func(context.Context) error, published func(bytes int64)) (generated bool, err error) {
	defer func() {
		release()
		if generated && published != nil {
			bytes, _ := trickplayDirBytes(TrickplayDir(baseDir, fileID))
			published(bytes)
		}
	}()

	// Another run may have finished the same set while this one waited for its turn
	if _, ok := TrickplayReady(baseDir, fileID, inputPath); ok {
		return false, nil
	}

	// Stale sets from a replaced source or a partial run would inflate the new manifest's count
	_ = os.RemoveAll(TrickplayDir(baseDir, fileID))

	if err := generateTrickplay(ctx, ffmpegPath, baseDir, fileID, inputPath, duration, interval, class, hold); err != nil {
		_ = os.RemoveAll(TrickplayDir(baseDir, fileID))
		// Cancelled runs are not broken files and must not earn the day-long back-off
		if ctx.Err() != nil || errors.Is(err, ffmpegrun.ErrBusy) || errors.Is(err, errTrickplaySourceChanged) ||
			errors.Is(err, ErrTrickplayPreempted) {
			return false, err
		}
		markTrickplayFailed(baseDir, fileID)
		return false, err
	}
	return true, nil
}

type TrickplaySetOnDisk struct {
	FileID      string
	Bytes       int64
	PublishedAt time.Time
}

// Only sets known does not report are walked for their size and returned in found, while published names every published set on disk
func TrickplayInventory(baseDir string, known func(fileID string) bool) (found []TrickplaySetOnDisk, published map[string]bool, err error) {
	root := filepath.Join(baseDir, "trickplay")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, map[string]bool{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	published = make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		manifest, err := os.Stat(filepath.Join(dir, "manifest.json"))
		if err != nil {
			continue
		}
		published[entry.Name()] = true
		if known(entry.Name()) {
			continue
		}
		bytes, err := trickplayDirBytes(dir)
		if errors.Is(err, os.ErrNotExist) {
			delete(published, entry.Name())
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		found = append(found, TrickplaySetOnDisk{FileID: entry.Name(), Bytes: bytes, PublishedAt: manifest.ModTime()})
	}
	return found, published, nil
}

func trickplayDirBytes(dir string) (int64, error) {
	var size int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// Returns the ids left without a set, including files that never had one. Files still generating keep their directory for the maintenance cleanup
func RemoveTrickplaySets(baseDir string, fileIDs []string) []string {
	var gone []string
	for _, fileID := range fileIDs {
		dir := TrickplayDir(baseDir, fileID)
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			gone = append(gone, fileID)
			continue
		}
		if removeIdleTrickplayDir(dir) == nil {
			gone = append(gone, fileID)
		}
	}
	return gone
}

// wanted reports whether a file still exists in a library that previews. Manifest-less dirs go once abandoned, failure markers once their back-off is over
func CleanupTrickplaySets(baseDir string, wanted func(fileID string) bool) []string {
	entries, err := os.ReadDir(filepath.Join(baseDir, "trickplay"))
	if err != nil {
		return nil
	}
	now := time.Now()
	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(baseDir, "trickplay", entry.Name())
		if wanted(entry.Name()) && !abandonedTrickplayDir(dir, now) {
			continue
		}
		if removeIdleTrickplayDir(dir) == nil {
			removed = append(removed, entry.Name())
		}
	}
	return removed
}

func abandonedTrickplayDir(dir string, now time.Time) bool {
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil {
		return false
	}
	if marker, err := os.Stat(filepath.Join(dir, "failed")); err == nil {
		return now.Sub(marker.ModTime()) >= trickplayFailBackoff
	}
	info, err := os.Stat(dir)
	return err == nil && now.Sub(info.ModTime()) >= abandonedTrickplayAge
}

// Runs holding their claim may be writing into the directory, so only unclaimed ones are removed
func removeIdleTrickplayDir(dir string) error {
	trickplay.mu.Lock()
	defer trickplay.mu.Unlock()
	if trickplay.running[filepath.Base(dir)] {
		return errors.New("trickplay generation is active")
	}
	return os.RemoveAll(dir)
}

// Non-nil hold is consulted before every batch. Its error ends the run, and while it waits the tiles stay
func generateTrickplay(ctx context.Context, ffmpegPath, baseDir, fileID, inputPath string, duration float64, interval int, class ffmpegrun.WorkClass, hold func(context.Context) error) error {
	source, err := os.Stat(inputPath)
	if err != nil {
		return err
	}
	dir := TrickplayDir(baseDir, fileID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !ValidTrickplayInterval(interval) {
		interval = TrickplayInterval
	}
	m := TrickplayManifest{Interval: interval, Columns: trickplayColumns, Rows: trickplayRows,
		SourceSize: source.Size(), SourceMTimeNano: source.ModTime().UnixNano()}
	sheet := trickplaySheet{dir: dir, manifest: &m}
	for start := 0.0; start < duration; start += trickplayBatchSeconds {
		if hold != nil {
			if err := hold(ctx); err != nil {
				return err
			}
		}
		// hold can last as long as a film, and tiles from two versions of a file must never share a set
		if !sameSource(inputPath, source) {
			return errTrickplaySourceChanged
		}
		span := math.Min(trickplayBatchSeconds, duration-start)
		planned := int(math.Ceil(span / float64(interval)))
		first := m.Count + 1
		// Only keyframes are decoded, which is what keeps a whole film to about a minute of one core
		args := ffmpegrun.BatchArgs(
			"-y", "-filter_threads", "1", "-threads", "1",
			"-skip_frame", "nokey", "-ss", fmt.Sprintf("%.3f", start), "-i", inputPath, "-t", fmt.Sprintf("%.3f", span),
			"-an", "-sn", "-vf", fmt.Sprintf("fps=1/%d:start_time=0,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2", interval, trickplayWidth, trickplayWidth),
			"-frames:v", fmt.Sprint(planned), "-c:v", "png", "-compression_level", "0", "-f", "image2",
			"-start_number", fmt.Sprint(first), filepath.Join(dir, "%05d.png"),
		)
		batch, cancel := context.WithTimeout(ctx, trickplayBatchTimeout)
		err := ffmpegrun.Run(batch, ffmpegBin(ffmpegPath), args, class)
		cancel()
		if err != nil {
			return fmt.Errorf("trickplay batch at %.3fs: %w", start, err)
		}
		produced := 0
		for ; produced < planned; produced++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			path := filepath.Join(dir, fmt.Sprintf("%05d.png", first+produced))
			err := sheet.addFile(path)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return fmt.Errorf("trickplay thumbnail %d: %w", first+produced, err)
			}
		}
		if produced == planned {
			continue
		}
		// ffmpeg stops at its last keyframe, which ends the video here and still fills the minute anywhere else
		if start+trickplayBatchSeconds >= duration {
			break
		}
		for ; produced < planned; produced++ {
			if err := sheet.repeatLast(); err != nil {
				return fmt.Errorf("trickplay batch at %.3fs: %w", start, err)
			}
		}
	}
	if m.Count == 0 {
		return errNoThumbnails
	}
	if err := sheet.flush(); err != nil {
		return err
	}
	if !sameSource(inputPath, source) {
		return errTrickplaySourceChanged
	}
	m.Published = time.Now().UnixNano()
	return writeTrickplayManifest(dir, &m)
}

// Frames arrive one at a time and a full sheet is written at once, so the directory never holds more than a minute of loose frames
type trickplaySheet struct {
	dir      string
	manifest *TrickplayManifest
	canvas   *image.RGBA
	last     image.Image
}

func (s *trickplaySheet) addFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	frame, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return s.add(frame)
}

// Stretches without a keyframe repeat the last frame, which keeps cell n at n intervals
func (s *trickplaySheet) repeatLast() error {
	if s.last == nil {
		return errNoThumbnails
	}
	return s.add(s.last)
}

func (s *trickplaySheet) add(frame image.Image) error {
	m, size := s.manifest, frame.Bounds().Size()
	if size.X < 1 || size.X > trickplayWidth || size.Y < 1 || size.Y > trickplayWidth {
		return errors.New("invalid thumbnail dimensions")
	}
	if m.Count == 0 {
		m.Width, m.Height = size.X, size.Y
	}
	if size.X != m.Width || size.Y != m.Height {
		return errors.New("trickplay thumbnail dimensions changed")
	}
	if s.canvas == nil {
		s.canvas = image.NewRGBA(image.Rect(0, 0, m.Width*m.Columns, m.Height*m.Rows))
	}
	cell := m.Count % (m.Columns * m.Rows)
	at := image.Pt(cell%m.Columns*m.Width, cell/m.Columns*m.Height)
	draw.Draw(s.canvas, image.Rectangle{Min: at, Max: at.Add(size)}, frame, frame.Bounds().Min, draw.Src)
	s.last = frame
	m.Count++
	if m.Count%(m.Columns*m.Rows) == 0 {
		return s.flush()
	}
	return nil
}

func (s *trickplaySheet) flush() error {
	if s.canvas == nil {
		return nil
	}
	pending, err := atomicfile.Create(filepath.Join(s.dir, trickplaySheetName(s.manifest.SheetCount())), 0o644)
	if err != nil {
		return err
	}
	defer pending.Abort()
	if err := jpeg.Encode(pending, s.canvas, &jpeg.Options{Quality: 80}); err != nil {
		return err
	}
	s.canvas = nil
	return pending.Commit()
}

// Written last and in one step, so a manifest on disk always describes a complete set
func writeTrickplayManifest(dir string, m *TrickplayManifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644)
}

func sameSource(inputPath string, source os.FileInfo) bool {
	current, err := os.Stat(inputPath)
	return err == nil && current.Size() == source.Size() && current.ModTime().Equal(source.ModTime())
}
