// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Offline download rendering, the one-shot mp4 a client stores for playback without the server

package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/workgroup"
)

const downloadFailBackoff = 6 * time.Hour

// ffmpeg rewrites .part and .progress continuously, so one untouched this long is a dead render's leftover
const downloadOrphanAge = 5 * time.Minute

// Empty AudioCopy is the plain aac-or-encode rule. Remux copies the video and every audio track of an original that only lacks its hvc1 tag
type DownloadVariant struct {
	MaxHeight int
	AudioLang string
	HEVC      bool
	AudioCopy string
	Remux     bool
}

// Only what changes the artifact is carried in the variant, so the set is rebuilt here rather than stored
func (v DownloadVariant) capabilities() ClientCapabilities {
	video := []string{baselineVideoCodec}
	if v.HEVC {
		video = append(video, "hevc")
	}
	return NewClientCapabilities(video, nil, nil)
}

type downloadState struct {
	mu            sync.Mutex
	running       map[string]bool
	owners        map[string]string
	cancels       map[string]context.CancelFunc
	videoLimit    *workgroup.Limiter
	audioLimit    *workgroup.Limiter
	subtitleLimit *workgroup.Limiter
}

var downloads = &downloadState{
	running:       map[string]bool{},
	owners:        map[string]string{},
	cancels:       map[string]context.CancelFunc{},
	videoLimit:    workgroup.NewLimiter(1),
	audioLimit:    workgroup.NewLimiter(2),
	subtitleLimit: workgroup.NewLimiter(1),
}

type DownloadsConfig struct {
	MaxConcurrent      int
	AudioMaxConcurrent int
}

// The limits arrive clamped by config.Load. Reducing one lets existing renders finish and holds queued work until usage falls below it
func ConfigureDownloads(cfg DownloadsConfig) {
	downloads.videoLimit.SetLimit(cfg.MaxConcurrent)
	downloads.audioLimit.SetLimit(cfg.AudioMaxConcurrent)
}

func DownloadDir(baseDir string) string {
	return filepath.Join(baseDir, "downloads")
}

func sanitizeLangKey(lang string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(lang) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
		if b.Len() >= 8 {
			break
		}
	}
	return b.String()
}

// Artifact names start with the file id and a dash, and the directory is read once however many files go
func RemoveDownloadArtifacts(baseDir string, fileIDs []string) {
	if len(fileIDs) == 0 {
		return
	}
	entries, err := os.ReadDir(DownloadDir(baseDir))
	if err != nil {
		return
	}
	removed := make(map[string]bool, len(fileIDs))
	lengths := map[int]bool{}
	for _, fileID := range fileIDs {
		removed[fileID] = true
		lengths[len(fileID)] = true
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		for length := range lengths {
			if len(name) > length && name[length] == '-' && removed[name[:length]] {
				_ = os.Remove(filepath.Join(DownloadDir(baseDir), name))
				break
			}
		}
	}
}

// The apps store this key, so its shape must not change
func downloadKey(fileID string, v DownloadVariant) string {
	key := fmt.Sprintf("%s-%d", fileID, v.MaxHeight)
	if lang := sanitizeLangKey(v.AudioLang); lang != "" {
		key += "-" + lang
	}
	if v.HEVC {
		key += "-hevc"
	}
	if audio := sanitizeLangKey(v.AudioCopy); audio != "" {
		key += "-" + audio
	}
	if v.Remux {
		key += "-remux"
	}
	return key
}

func downloadMP4Path(baseDir, fileID string, v DownloadVariant) string {
	return filepath.Join(DownloadDir(baseDir), downloadKey(fileID, v)+".mp4")
}

func DownloadReady(baseDir, fileID, inputPath string, v DownloadVariant) (string, int64, bool) {
	return renderReadyAt(downloadMP4Path(baseDir, fileID, v), inputPath)
}

// The source signature beside the stable client key invalidates obsolete and interrupted renders
func renderSource(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), nil
}

var errRenderSourceChanged = errors.New("media changed during rendering")

func publishRender(final, source, startedWith string) error {
	current, err := renderSource(source)
	if err != nil {
		return err
	}
	if current != startedWith {
		return errRenderSourceChanged
	}
	marker := final + ".source"
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(final+".part", final); err != nil {
		return err
	}
	return atomicfile.WriteFile(marker, []byte(current), 0o644)
}

// Zero-byte artifact is a render that produced nothing and would otherwise be served as finished forever
func renderReadyAt(path, source string) (string, int64, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", 0, false
	}
	stamp, err := os.ReadFile(path + ".source")
	if err != nil {
		return "", 0, false
	}
	current, err := renderSource(source)
	if err != nil || string(stamp) != current {
		return "", 0, false
	}
	return path, info.Size(), true
}

func DownloadInProgress(fileID string, v DownloadVariant) bool {
	return renderInProgressForKey(downloadKey(fileID, v))
}

func renderInProgressForKey(key string) bool {
	downloads.mu.Lock()
	defer downloads.mu.Unlock()
	return downloads.running[key]
}

func downloadFailedRecently(baseDir, fileID string, v DownloadVariant) bool {
	return DownloadRetryAfter(baseDir, fileID, v) > 0
}

func DownloadRetryAfter(baseDir, fileID string, v DownloadVariant) time.Duration {
	return renderRetryAfterForKey(baseDir, downloadKey(fileID, v))
}

func renderRetryAfterForKey(baseDir, key string) time.Duration {
	return retryAfterMarker(filepath.Join(DownloadDir(baseDir), key+".failed"), downloadFailBackoff)
}

// 0 once the window has passed or no attempt has failed yet
func retryAfterMarker(path string, window time.Duration) time.Duration {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	remaining := window - time.Since(info.ModTime())
	if remaining < 0 {
		return 0
	}
	return remaining
}

type DownloadProgressInfo struct {
	Percent float64
	Speed   float64
}

// Percent runs 0 to 100, parsed from ffmpeg -progress against the probed duration
func DownloadProgressStatus(baseDir, fileID string, v DownloadVariant, durationSeconds float64) DownloadProgressInfo {
	return downloadProgressForKey(baseDir, downloadKey(fileID, v), durationSeconds)
}

func downloadProgressForKey(baseDir, key string, durationSeconds float64) DownloadProgressInfo {
	var out DownloadProgressInfo
	file, err := os.Open(filepath.Join(DownloadDir(baseDir), key+".progress"))
	if err != nil {
		return out
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return out
	}
	offset := max(int64(0), stat.Size()-(16<<10))
	data := make([]byte, stat.Size()-offset)
	n, err := file.ReadAt(data, offset)
	if err != nil && err != io.EOF {
		return out
	}
	data = data[:n]
	if offset > 0 {
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			data = data[newline+1:]
		} else {
			return out
		}
	}
	// The writer may still be extending the last line while this request reads it
	newline := bytes.LastIndexByte(data, '\n')
	if newline < 0 {
		return out
	}
	data = data[:newline]
	lines := strings.Split(string(data), "\n")
	gotTime, gotSpeed := false, false
	for i := len(lines) - 1; i >= 0 && (!gotTime || !gotSpeed); i-- {
		line := strings.TrimSpace(lines[i])
		if val, ok := strings.CutPrefix(line, "out_time_us="); ok && !gotTime {
			gotTime = true
			if us, err := strconv.ParseInt(val, 10, 64); err == nil && durationSeconds > 0 {
				pct := float64(us) / 1e6 / durationSeconds * 100
				if pct < 0 {
					pct = 0
				}
				if pct > 99 {
					pct = 99
				}
				out.Percent = pct
			}
		} else if val, ok := strings.CutPrefix(line, "speed="); ok && !gotSpeed {
			gotSpeed = true
			val = strings.TrimSuffix(strings.TrimSpace(val), "x")
			if f, err := strconv.ParseFloat(val, 64); err == nil && f > 0 && !math.IsInf(f, 0) {
				out.Speed = f
			}
		}
	}
	return out
}

type downloadPlan struct {
	copyVideo bool
	copyAudio bool
	allAudio  bool
}

func (p downloadPlan) mode() string {
	switch {
	case p.copyVideo && p.copyAudio:
		return "remux"
	case p.copyVideo:
		return "copy-video+encode-audio"
	case p.copyAudio:
		return "encode-video+copy-audio"
	default:
		return "encode"
	}
}

func copyableVideoProfile(profile string) bool {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "constrained baseline", "baseline", "main", "high":
		return true
	}
	return false
}

// Copyable or direct-playable by an h264 client means 8-bit 4:2:0 within level 5.1
func CopyableH264(v *Stream) bool {
	return CanonicalVideoCodec(v.CodecName) == "h264" &&
		v.PixFmt == "yuv420p" &&
		copyableVideoProfile(v.Profile) &&
		(v.Level == 0 || v.Level <= 51)
}

// Main or Main 10 at 4:2:0 within level 5.1, which ffprobe reports as 153
func CopyableHEVC(v *Stream) bool {
	if CanonicalVideoCodec(v.CodecName) != "hevc" {
		return false
	}
	switch v.PixFmt {
	case "yuv420p", "yuv420p10le":
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v.Profile)) {
	case "main", "main 10":
	default:
		return false
	}
	return v.Level == 0 || v.Level <= 153
}

// The API layer forks the cache key only when HEVC support changes the artifact
func HEVCRemuxEligible(info *MediaInfo, maxHeight int) bool {
	if info == nil {
		return false
	}
	v := info.PrimaryVideo()
	return v != nil && v.Height > 0 && (maxHeight == 0 || maxHeight >= v.QualityHeight()) && CopyableHEVC(v)
}

// The requested language when the file has it, else the first audio stream as "0:a:0" picks it
func selectedAudioStream(info *MediaInfo, lang string) *Stream {
	if idx, ok := SelectAudioStream(info, lang); ok {
		for i := range info.Streams {
			if info.Streams[i].Index == idx {
				return &info.Streams[i]
			}
		}
	}
	audios := info.AudioStreams()
	if len(audios) == 0 {
		return nil
	}
	return &audios[0]
}

// Offline renders are niced batch work whose output is kept, so a slower preset is a pure quality and size win
const downloadPreset = "fast"

// Phone players that consume offline files downmix a surround track badly
const downloadMaxAudioChannels = 2

// TrueHD has no mp4 tag and DTS in mp4 plays on almost nothing, so both re-encode regardless
var downloadCopyableAudio = map[string]bool{
	"aac":  true,
	"ac3":  true,
	"eac3": true,
	"mp3":  true,
	"alac": true,
}

// Empty when the artifact would not differ, as for AAC, which already copies
func AudioCopyToken(info *MediaInfo, audioLang string, caps ClientCapabilities) string {
	if info == nil {
		return ""
	}
	a := selectedAudioStream(info, audioLang)
	if a == nil || a.Channels < 1 || a.Channels > downloadMaxAudioChannels {
		return ""
	}
	codec := CanonicalAudioCodec(a.CodecName)
	if codec == baselineAudioCodec || !downloadCopyableAudio[codec] {
		return ""
	}
	if !caps.SupportsAudioCodec(a.CodecName) {
		return ""
	}
	return codec
}

// Copying needs the stream playable on the requesting device, and an unknown probe field fails toward encoding
func planDownload(info *MediaInfo, variant DownloadVariant) downloadPlan {
	var plan downloadPlan
	if info == nil {
		return plan
	}
	if variant.Remux {
		return downloadPlan{copyVideo: true, copyAudio: true, allAudio: true}
	}
	caps := variant.capabilities()
	if v := info.PrimaryVideo(); v != nil &&
		v.Height > 0 && (variant.MaxHeight == 0 || variant.MaxHeight >= v.QualityHeight()) &&
		CanCopyVideo(v, caps) {
		plan.copyVideo = true
	}
	audio := selectedAudioStream(info, variant.AudioLang)
	if variant.AudioCopy != "" {
		// Re-checked against the source, so a stale key naming a codec the file lacks encodes instead of mislabelling
		plan.copyAudio = audio != nil &&
			CanonicalAudioCodec(audio.CodecName) == variant.AudioCopy &&
			audio.Channels >= 1 && audio.Channels <= downloadMaxAudioChannels
	} else {
		plan.copyAudio = CanCopyAudio(audio, ClientCapabilities{}, downloadMaxAudioChannels)
	}
	return plan
}

func downloadBitrateKbps(srcW, srcH, height int) int {
	if height == srcH {
		if kbps := scopeKbps(srcW, srcH); kbps > 0 {
			return kbps
		}
	}
	for _, rung := range ladderFor(srcW, srcH) {
		if height >= rung.h {
			return rung.kbps
		}
	}
	return variantLadder[len(variantLadder)-1].kbps
}

// The default-flagged track wins, and ok is false with no match
func SelectAudioStream(info *MediaInfo, lang string) (int, bool) {
	lang = NormalizeLang(lang)
	if info == nil || lang == "" {
		return 0, false
	}
	found := -1
	for _, s := range info.AudioStreams() {
		if NormalizeLang(s.Language) != lang {
			continue
		}
		if s.Default {
			return s.Index, true
		}
		if found < 0 {
			found = s.Index
		}
	}
	if found < 0 {
		return 0, false
	}
	return found, true
}

// Matches what "0:a:0" picks, the default-flagged audio stream, else the first one
func DefaultAudioLang(info *MediaInfo) string {
	if info == nil {
		return ""
	}
	streams := info.AudioStreams()
	if len(streams) == 0 {
		return ""
	}
	for _, s := range streams {
		if s.Default {
			return NormalizeLang(s.Language)
		}
	}
	return NormalizeLang(streams[0].Language)
}

// hev1 keeps its parameter sets in-band, which iOS refuses, so such an original travels as a copy remux tagged hvc1
func OriginalNeedsRetag(info *MediaInfo) bool {
	if info == nil {
		return false
	}
	v := info.PrimaryVideo()
	return v != nil && CanonicalVideoCodec(v.CodecName) == "hevc" && v.CodecTag == "hev1"
}

// Successful renders prune the cache to maxCacheBytes, where 0 disables pruning
func EnsureDownloadMP4(ctx context.Context, caps *Capabilities, ffmpegPath, baseDir, userID, fileID, inputPath string, v DownloadVariant, info *MediaInfo, maxCacheBytes int64) error {
	if fileID == "" || inputPath == "" || strings.TrimSpace(baseDir) == "" || info == nil {
		return nil
	}
	if downloadFailedRecently(baseDir, fileID, v) {
		return nil
	}
	return startRender(renderSpec{
		ctx:           ctx,
		key:           downloadKey(fileID, v),
		userID:        userID,
		baseDir:       baseDir,
		label:         "Download",
		timeout:       4 * time.Hour,
		maxCacheBytes: maxCacheBytes,
		limiter:       downloads.videoLimit,
		ready: func() bool {
			_, _, ok := DownloadReady(baseDir, fileID, inputPath, v)
			return ok
		},
		artifactPath: func() string { return downloadMP4Path(baseDir, fileID, v) },
		generate: func(renderCtx context.Context) error {
			return generateDownloadMP4(renderCtx, caps, ffmpegPath, baseDir, fileID, inputPath, v, info)
		},
	})
}

func CancelDownloadRender(fileID string, v DownloadVariant) bool {
	return cancelRenderForKey(downloadKey(fileID, v))
}

func cancelRenderForKey(key string) bool {
	downloads.mu.Lock()
	cancel := downloads.cancels[key]
	downloads.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func markDownloadFailed(baseDir, key string) {
	dir := DownloadDir(baseDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logbuffer.Log("error", "downloads", fsdiag.WriteError("create download directory", dir, err))
		return
	}
	if err := os.WriteFile(filepath.Join(dir, key+".failed"), []byte("1"), 0o644); err != nil {
		logbuffer.Log("error", "downloads", fsdiag.WriteError("write download failure marker", dir, err))
	}
}

type downloadJob struct {
	caps         *Capabilities
	info         *MediaInfo
	inputPath    string
	audioMap     string
	height       int
	bitrate      int
	progressPath string
	part         string
}

func (j downloadJob) args(plan downloadPlan, useHW bool, upload string) []string {
	var inputArgs, outputArgs []string
	if plan.copyVideo {
		outputArgs = []string{"-c:v", "copy"}
		// HEVC in mp4 must carry the hvc1 brand, since Safari, iOS and some Android players refuse hev1
		if v := j.info.PrimaryVideo(); v != nil && CanonicalVideoCodec(v.CodecName) == "hevc" {
			outputArgs = append(outputArgs, "-tag:v", "hvc1")
		}
	} else {
		inputArgs, outputArgs = videoEncodeArgs(j.caps, downloadPreset, j.height, j.bitrate, useHW, hdrFromStream(j.info.PrimaryVideo()), nil, upload)
	}
	audioMap := j.audioMap
	if plan.allAudio {
		audioMap = "0:a"
	}
	args := ffmpegrun.BatchArgs("-y")
	args = append(args, inputArgs...)
	args = append(args, "-threads", strconv.Itoa(downloadEncodeThreads()), "-i", j.inputPath, "-map", "0:v:0", "-map", audioMap)
	args = append(args, outputArgs...)
	if !plan.copyVideo {
		// Capped so an offline render can never claim every core from the latency-sensitive live transcodes
		args = append(args, "-threads", strconv.Itoa(downloadEncodeThreads()))
	}
	if plan.copyAudio {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, audioEncodeArgs(0, 0)...)
	}
	return append(args,
		"-sn",
		"-movflags", "+faststart",
		"-progress", j.progressPath,
		"-f", "mp4",
		j.part,
	)
}

func generateDownloadMP4(ctx context.Context, caps *Capabilities, ffmpegPath, baseDir, fileID, inputPath string, variant DownloadVariant, info *MediaInfo) error {
	ffmpegPath = ffmpegBin(ffmpegPath)
	dir := DownloadDir(baseDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("%s: %w", fsdiag.WriteError("create download directory", dir, err), err)
	}

	height, srcW, srcH := 1080, 0, 0
	if v := info.PrimaryVideo(); v != nil && v.Height > 0 {
		height, srcW, srcH = v.Height, v.Width, v.Height
	}
	height = cappedHeight(srcW, height, variant.MaxHeight)

	key := downloadKey(fileID, variant)
	final := downloadMP4Path(baseDir, fileID, variant)
	job := downloadJob{
		caps:         caps,
		info:         info,
		inputPath:    inputPath,
		audioMap:     "0:a:0?",
		height:       height,
		bitrate:      downloadBitrateKbps(srcW, srcH, height),
		progressPath: filepath.Join(dir, key+".progress"),
		part:         final + ".part",
	}
	// Mapping by absolute stream index survives attachment and mjpeg streams, and no match falls back to the default track
	if idx, ok := SelectAudioStream(info, variant.AudioLang); ok {
		job.audioMap = fmt.Sprintf("0:%d", idx)
	}

	useHW := caps != nil && caps.Selected != HWNone

	plan := planDownload(info, variant)
	started := time.Now()
	logbuffer.Logf("info", "downloads", "Render start key=%s mode=%s encoder=%s height=%d",
		key, plan.mode(), encoderLabel(plan, caps, useHW), height)

	retryable := func(err error) bool {
		return err != nil && ctx.Err() == nil && !errors.Is(err, ffmpegrun.ErrBusy) && !storageFull(err)
	}
	attempt := func(p downloadPlan, hw bool) error {
		guard := ffmpegrun.Guard{}
		if hw && !p.copyVideo {
			guard.StopOn = noHWDecoderLine
		}
		err := ffmpegrun.RunGuarded(ctx, ffmpegPath, job.args(p, hw, ""), ffmpegrun.Download, guard)
		if hw && !p.copyVideo && retryable(err) && decodeRefused(err) {
			logbuffer.Logf("info", "downloads", "The GPU cannot decode the source of %s, decoding on the CPU and encoding on the GPU", key)
			_ = os.Remove(job.part)
			err = ffmpegrun.RunGuarded(ctx, ffmpegPath, job.args(p, hw, uploadFormat(info.PrimaryVideo())), ffmpegrun.Download, ffmpegrun.Guard{})
		}
		return err
	}

	stamp, err := renderSource(inputPath)
	if err != nil {
		return err
	}
	err = attempt(plan, useHW)
	if retryable(err) && plan.allAudio {
		// Some audio codecs a phone decodes have no mp4 tag. The remux only runs for a client that plays the source, so its HEVC still copies
		logbuffer.Logf("warn", "downloads", "The full remux of %s did not work out, falling back to the default track: %v", key, err)
		_ = os.Remove(job.part)
		plan = planDownload(info, DownloadVariant{HEVC: HEVCRemuxEligible(info, 0)})
		err = attempt(plan, useHW)
	}
	if retryable(err) && (plan.copyVideo || plan.copyAudio) {
		// Stream copy can fail on corrupt extradata or muxer edge cases, so degrade to a full encode
		logbuffer.Logf("warn", "downloads", "The %s render of %s did not work out, falling back to a full encode: %v", plan.mode(), key, err)
		_ = os.Remove(job.part)
		plan = downloadPlan{}
		err = attempt(plan, useHW)
	}
	if retryable(err) && useHW && !plan.copyVideo {
		logbuffer.Logf("warn", "downloads", "Hardware encoding of %s did not work out, retrying in software: %v", key, err)
		_ = os.Remove(job.part)
		err = attempt(plan, false)
	}
	if err != nil {
		return err
	}
	if err := publishRender(final, inputPath, stamp); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, key+".failed"))

	wall := time.Since(started)
	realtime := 0.0
	if wall > 0 && info.Duration > 0 {
		realtime = info.Duration / wall.Seconds()
	}
	var size int64
	if st, statErr := os.Stat(final); statErr == nil {
		size = st.Size()
	}
	logbuffer.Logf("info", "downloads", "Render done key=%s mode=%s wall=%s realtime=%.1fx size=%.1fMB",
		key, plan.mode(), wall.Round(time.Second), realtime, float64(size)/1e6)
	return nil
}

// Leaves scheduler headroom for live playback transcodes on the same host
func downloadEncodeThreads() int {
	n := max(runtime.NumCPU()-2, 1)
	return n
}

// ok is false when the host cannot honor it
func forcedSelection(caps *Capabilities, pref string) (HWAccel, bool) {
	var hw HWAccel
	switch pref {
	case "nvenc":
		hw = HWNVENC
	case "qsv":
		hw = HWQSV
	case string(HWVAAPI):
		hw = HWVAAPI
	default:
		return HWNone, false
	}
	if !caps.supports(hw) {
		return HWNone, false
	}
	return hw, true
}

func encoderLabel(plan downloadPlan, caps *Capabilities, useHW bool) string {
	if plan.copyVideo {
		return "copy"
	}
	if useHW && caps != nil {
		return h264Encoder(caps.Selected)
	}
	return h264Encoder(HWNone)
}

// Runs after each successful render and at startup
func PruneDownloadCache(baseDir string, maxBytes int64) {
	files, total := scanDownloadCache(baseDir, true)
	if maxBytes <= 0 {
		return
	}
	pruneOldest(files, total, maxBytes, 0, func(path string) error {
		if err := os.Remove(path); err != nil {
			return err
		}
		_ = os.Remove(path + ".source")
		return nil
	})
}

func DownloadCacheSize(baseDir string) int64 {
	_, total := scanDownloadCache(baseDir, false)
	return total
}

func scanDownloadCache(baseDir string, removeOrphans bool) ([]prunable, int64) {
	dir := DownloadDir(baseDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}
	now := time.Now()
	var files []prunable
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		path := filepath.Join(dir, name)
		switch {
		case strings.HasSuffix(name, ".mp4"), strings.HasSuffix(name, ".m4a"), strings.HasSuffix(name, ".vtt"):
			total += info.Size()
			// Render still registered for the key has not handed its file over yet, so evicting it only makes the client ask again
			if renderInProgressForKey(artifactKey(name)) {
				continue
			}
			files = append(files, prunable{path: path, size: info.Size(), modTime: info.ModTime()})
		case strings.HasSuffix(name, ".source"):
			if removeOrphans {
				if _, err := os.Stat(strings.TrimSuffix(path, ".source")); os.IsNotExist(err) {
					_ = os.Remove(path)
				}
			}
		case strings.HasSuffix(name, ".part"), strings.HasSuffix(name, ".progress"):
			// Half-written renders occupy the disk like finished ones, so they count against the budget either way
			total += info.Size()
			if removeOrphans && now.Sub(info.ModTime()) > downloadOrphanAge && removeOrphanedArtifact(path, name) {
				total -= info.Size()
			}
		}
	}
	return files, total
}

// Holding the running map across the delete keeps a render from registering underneath it
func removeOrphanedArtifact(path, name string) bool {
	downloads.mu.Lock()
	defer downloads.mu.Unlock()
	if downloads.running[artifactKey(name)] {
		return false
	}
	return os.Remove(path) == nil
}

func artifactKey(name string) string {
	key := strings.TrimSuffix(strings.TrimSuffix(name, ".part"), ".progress")
	for _, ext := range []string{".mp4", ".m4a", ".vtt"} {
		key = strings.TrimSuffix(key, ext)
	}
	return key
}
