// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Offline downloads for the mobile apps, direct-playable files as-is and everything else through a one-shot mp4 render

package api

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Next to the metadata cache so renders survive restarts, which the HLS cache in /tmp may not
func (s *Server) downloadBaseDir() string {
	return s.config.MetadataCachePath
}

func (s *Server) downloadCacheMaxBytes() int64 {
	return cacheBudgetBytes(s.currentTranscodingSettings().DownloadCacheMaxGB)
}

// Writes the error response itself on failure
func (s *Server) resolveDownloadFile(c *gin.Context, rawID string) (uuid.UUID, string, bool) {
	fileID, err := s.parseCurrentFile(c, rawID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return uuid.Nil, "", false
	}
	if !s.requestCanPlayMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return uuid.Nil, "", false
	}
	filePath, err := s.openableMediaFile(c.Request.Context(), fileID)
	if err != nil {
		respondMediaFileError(c, err)
		return uuid.Nil, "", false
	}
	return fileID, filePath, true
}

func maxHeightParam(value string) int {
	h, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || h < 0 {
		return 0
	}
	return h
}

// Equal renders share one cache artifact, so a redundant language and an irrelevant HEVC flag both fold away
func downloadVariant(maxHeight int, rawLang string, caps transcode.ClientCapabilities, info *transcode.MediaInfo, filePath string) transcode.DownloadVariant {
	v := transcode.DownloadVariant{MaxHeight: maxHeight, AudioLang: transcode.NormalizeLang(rawLang)}
	if caps.HEVC() && transcode.HEVCRemuxEligible(info, maxHeight) {
		v.HEVC = true
	}
	if v.AudioLang != "" && info != nil {
		if transcode.DefaultAudioLang(info) == v.AudioLang {
			v.AudioLang = ""
		} else if _, ok := transcode.SelectAudioStream(info, v.AudioLang); !ok {
			v.AudioLang = ""
		}
	}
	// After the language fold, so the token describes the track the render will really map
	v.AudioCopy = transcode.AudioCopyToken(info, v.AudioLang, caps)
	// Every client that would get the original shares one remux, since the copy does not depend on the height or the codecs asked for
	if v.AudioLang == "" && transcode.OriginalNeedsRetag(info) && transcode.SourceFitsHeight(info, maxHeight) && transcode.CanDirectPlay(info, filePath, caps) {
		return transcode.DownloadVariant{Remux: true}
	}
	return v
}

// Numbered like the live player's list, and never nil, so the wire always carries a list
func downloadSubtitles(fileID uuid.UUID, filePath string, info *transcode.MediaInfo) []directPlaySubtitle {
	if info == nil || mediatype.IsAudioFile(filePath) || isAudioOnlyInfo(info) {
		return []directPlaySubtitle{}
	}
	return textSubtitles(transcode.BuildSubtitleRenditions(info, filePath), func(i int) string {
		return fmt.Sprintf("/api/downloads/subtitles/%s/%d", fileID, i)
	}, nil)
}

// Behind the header auth the download itself uses. 202 with Retry-After while the background extraction runs, 503 during its back-off
func (s *Server) downloadSubtitle(c *gin.Context) {
	fileID, filePath, ok := s.resolveDownloadFile(c, c.Param("media_file_id"))
	if !ok {
		return
	}
	sub, ok := textSubtitleRendition(c, filePath, c.Param("index"))
	if !ok {
		return
	}
	base, id := s.downloadBaseDir(), fileID.String()
	path, ready := transcode.DownloadSubtitleReady(base, id, filePath, sub)
	if !ready {
		if retry := transcode.DownloadSubtitleRetryAfter(base, id, sub); retry > 0 {
			writeSubtitleUnavailable(c, &transcode.SubtitleFailure{RetryAfter: retry, Err: transcode.ErrSubtitleBackoff})
			return
		}
		userID, _ := s.currentUserID(c)
		if err := transcode.EnsureDownloadSubtitle(s.bgCtx(), transcode.FFmpegBin, base, userID.String(), id, filePath, sub, s.downloadCacheMaxBytes()); err != nil {
			writeTranscoderBusy(c)
			return
		}
		path, ready = waitForDownloadSubtitle(c.Request.Context(), base, id, filePath, sub)
	}
	if !ready {
		if retry := transcode.DownloadSubtitleRetryAfter(base, id, sub); retry > 0 {
			writeSubtitleUnavailable(c, &transcode.SubtitleFailure{RetryAfter: retry, Err: transcode.ErrSubtitleBackoff})
			return
		}
		c.Header("Retry-After", "15")
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusAccepted, gin.H{"status": "processing"})
		return
	}
	c.Header("Cache-Control", "private, max-age=3600")
	c.Header("Content-Type", "text/vtt; charset=utf-8")
	c.File(path)
}

func waitForDownloadSubtitle(ctx context.Context, base, fileID, filePath string, sub transcode.SubtitleRendition) (string, bool) {
	deadline := time.NewTimer(subtitleTrackWait)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if path, ready := transcode.DownloadSubtitleReady(base, fileID, filePath, sub); ready || !transcode.DownloadSubtitleInProgress(fileID, sub) {
			return path, ready
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-deadline.C:
			return "", false
		case <-tick.C:
		}
	}
}

// The params mirror the JSON body the prepare endpoint takes
func clientCapabilitiesFromQuery(c *gin.Context) transcode.ClientCapabilities {
	return transcode.ClientCapabilitiesFromParams(c.Query("codecs"), c.Query("audio_codecs"), c.Query("containers"), c.Query("video_limits"))
}

// Zero unless it is a sanctioned value, which keeps cache keys bounded
func parseAudioKbps(raw string) int {
	kbps, _ := strconv.Atoi(strings.TrimSpace(raw))
	if transcode.AllowedAudioKbps[kbps] {
		return kbps
	}
	return 0
}

func (s *Server) serveDownloadFile(c *gin.Context, path, downloadName, container string) {
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", downloadName))
	c.Header("X-Matinee-Container", container)
	s.serveFileRange(c, path)
}

// Zero keeps the original bytes, and compat means the client cannot decode the original
func downloadAudioRendition(requestedKbps int, info *transcode.MediaInfo, filePath string, caps transcode.ClientCapabilities) (int, bool) {
	compat := false
	if info != nil && isAudioOnlyInfo(info) {
		obstacle, _ := transcode.DirectPlayAudioObstacle(info, filePath, caps)
		compat = obstacle != ""
	}
	if compat && requestedKbps == 0 {
		return compatAudioKbps, true
	}
	return requestedKbps, compat
}

// Clients that cannot decode the original are told to prepare instead of getting bytes they cannot play
func (s *Server) serveAudioDownload(c *gin.Context, fileID uuid.UUID, filePath, baseName, container string, kbps int, compat bool) {
	if kbps > 0 {
		if path, _, ready := transcode.AudioRenditionReady(s.downloadBaseDir(), fileID.String(), filePath, kbps); ready {
			stem := strings.TrimSuffix(baseName, filepath.Ext(baseName))
			s.serveDownloadFile(c, path, stem+".m4a", "m4a")
			return
		}
		if compat {
			c.JSON(http.StatusConflict, gin.H{"error": "transcode_required", "media_file_id": fileID.String()})
			return
		}
	}
	s.serveDownloadFile(c, filePath, baseName, container)
}

// Answers 409 transcode_required when neither the original nor a render will do, and the client then prepares and polls
func (s *Server) downloadMediaFile(c *gin.Context) {
	fileID, filePath, ok := s.resolveDownloadFile(c, c.Param("id"))
	if !ok {
		return
	}
	maxHeight := maxHeightParam(c.Query("max_height"))
	baseName := filepath.Base(filePath)
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
	caps := clientCapabilitiesFromQuery(c)
	requestedKbps := parseAudioKbps(c.Query("audio_kbps"))

	// Clients that negotiated audio codecs are judged on what the file really holds, so it gets probed
	if mediatype.IsAudioFile(filePath) && !caps.NegotiatesAudio() {
		s.serveAudioDownload(c, fileID, filePath, baseName, container, requestedKbps, false)
		return
	}

	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, probeErr := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()

	if mediatype.IsAudioFile(filePath) || (probeErr == nil && isAudioOnlyInfo(info)) {
		kbps, compat := downloadAudioRendition(requestedKbps, info, filePath, caps)
		s.serveAudioDownload(c, fileID, filePath, baseName, container, kbps, compat)
		return
	}
	variant := downloadVariant(maxHeight, c.Query("audio_lang"), caps, info, filePath)
	if downloadUsesOriginal(filePath, info, variant, caps) {
		s.serveDownloadFile(c, filePath, baseName, container)
		return
	}

	if prepared, _, ready := transcode.DownloadReady(s.downloadBaseDir(), fileID.String(), filePath, variant); ready {
		stem := strings.TrimSuffix(baseName, filepath.Ext(baseName))
		s.serveDownloadFile(c, prepared, stem+".mp4", "mp4")
		return
	}

	c.JSON(http.StatusConflict, gin.H{"error": "transcode_required", "media_file_id": fileID.String()})
}

// Phones check free space against this and reserve each file's share until it lands. The source size is what a remux ends up at and bounds a transcode
func (s *Server) estimateDownload(c *gin.Context) {
	var req struct {
		MediaFileIDs []string `json:"media_file_ids"`
	}
	if !bindJSON(c, &req) || len(req.MediaFileIDs) == 0 {
		if len(req.MediaFileIDs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "media_file_ids required"})
		}
		return
	}
	if len(req.MediaFileIDs) > maxListLimit {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Too many files in one request"})
		return
	}
	var total int64
	files := make(map[string]int64, len(req.MediaFileIDs))
	for _, raw := range req.MediaFileIDs {
		fileID, err := s.parseCurrentFile(c, raw)
		if err != nil || !s.requestCanPlayMediaFile(c, fileID) {
			respondMediaFileError(c, errMediaFileMissing)
			return
		}
		var size sql.NullInt64
		if err := s.db.QueryRow(`SELECT file_size FROM media_files WHERE id = $1`, fileID).Scan(&size); err != nil {
			respondMediaFileError(c, errMediaFileMissing)
			return
		}
		total += size.Int64
		files[raw] = size.Int64
	}
	c.JSON(http.StatusOK, gin.H{"bytes": total, "files": files})
}

func downloadUsesOriginal(path string, info *transcode.MediaInfo, variant transcode.DownloadVariant, caps transcode.ClientCapabilities) bool {
	return mediatype.IsAudioFile(path) || (info != nil && (isAudioOnlyInfo(info) ||
		(!variant.Remux && transcode.SourceFitsHeight(info, variant.MaxHeight) && variant.AudioLang == "" && transcode.CanDirectPlay(info, path, caps))))
}

type downloadRequest struct {
	MediaFileID string   `json:"media_file_id" binding:"required"`
	MaxHeight   int      `json:"max_height"`
	AudioLang   string   `json:"audio_lang"`
	AudioKbps   int      `json:"audio_kbps"`
	VideoCodecs []string `json:"video_codecs"`
	AudioCodecs []string `json:"audio_codecs"`
	Containers  []string `json:"containers"`
	VideoLimits []string `json:"video_limits"`
}

func (r downloadRequest) capabilities() transcode.ClientCapabilities {
	return transcode.NewClientCapabilities(r.VideoCodecs, r.AudioCodecs, r.Containers).WithVideoLimits(r.VideoLimits)
}

// Prepare and cancel name the same render, so they read the same request. Writes the refusal itself
func (s *Server) bindDownloadRequest(c *gin.Context) (downloadRequest, uuid.UUID, string, bool) {
	var req downloadRequest
	if !bindJSON(c, &req) {
		return req, uuid.Nil, "", false
	}
	req.MaxHeight = max(req.MaxHeight, 0)
	fileID, filePath, ok := s.resolveDownloadFile(c, req.MediaFileID)
	return req, fileID, filePath, ok
}

func (s *Server) prepareDownload(c *gin.Context) {
	req, fileID, filePath, ok := s.bindDownloadRequest(c)
	if !ok {
		return
	}

	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, probeErr := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	caps := req.capabilities()

	if mediatype.IsAudioFile(filePath) || (probeErr == nil && isAudioOnlyInfo(info)) {
		if kbps, compat := downloadAudioRendition(req.AudioKbps, info, filePath, caps); kbps > 0 {
			s.prepareAudioDownload(c, fileID, filePath, kbps, info, compat)
			return
		}
	}
	variant := downloadVariant(req.MaxHeight, req.AudioLang, caps, info, filePath)

	if downloadUsesOriginal(filePath, info, variant, caps) {
		container := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
		c.JSON(http.StatusOK, gin.H{"status": "ready", "source": "original", "container": container, "subtitles": downloadSubtitles(fileID, filePath, info)})
		return
	}
	if probeErr != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "Media file could not be probed"})
		return
	}
	if _, _, ready := transcode.DownloadReady(s.downloadBaseDir(), fileID.String(), filePath, variant); ready {
		c.JSON(http.StatusOK, gin.H{"status": "ready", "container": "mp4", "subtitles": downloadSubtitles(fileID, filePath, info)})
		return
	}
	if retryAfter := transcode.DownloadRetryAfter(s.downloadBaseDir(), fileID.String(), variant); retryAfter > 0 {
		c.JSON(http.StatusOK, gin.H{
			"status":              "failed",
			"reason":              "transcode failed recently, in retry back-off",
			"retry_after_seconds": int(retryAfter.Seconds()),
		})
		return
	}

	userID, _ := s.currentUserID(c)
	if err := transcode.EnsureDownloadMP4(
		s.bgCtx(), s.transcoder.Capabilities(), transcode.FFmpegBin, s.downloadBaseDir(),
		userID.String(), fileID.String(), filePath, variant, info, s.downloadCacheMaxBytes(),
	); err != nil {
		writeTranscoderBusy(c)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "processing"})
}

// Sources at or below the target stay original unless the client cannot decode them
func (s *Server) prepareAudioDownload(c *gin.Context, fileID uuid.UUID, filePath string, kbps int, info *transcode.MediaInfo, required bool) {
	if !transcode.AllowedAudioKbps[kbps] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid audio_kbps"})
		return
	}
	switch state := s.resolveAudioVariant(c, fileID, filePath, kbps, info, true, required); state.mode {
	case audioVariantOriginal:
		container := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
		c.JSON(http.StatusOK, gin.H{"status": "ready", "source": "original", "container": container})
	case audioVariantReady:
		c.JSON(http.StatusOK, gin.H{"status": "ready", "container": "m4a"})
	case audioVariantUnavailable:
		writeTranscoderBusy(c)
	case audioVariantBackoff:
		c.JSON(http.StatusOK, gin.H{
			"status":              "failed",
			"reason":              "transcode failed recently, in retry back-off",
			"retry_after_seconds": int(state.retryAfter.Seconds()),
		})
	default:
		c.JSON(http.StatusAccepted, gin.H{"status": "processing"})
	}
}

// Client-side cancels must free the render slot instead of finishing an abandoned movie
func (s *Server) cancelDownloadRender(c *gin.Context) {
	req, fileID, filePath, ok := s.bindDownloadRequest(c)
	if !ok {
		return
	}

	if req.AudioKbps > 0 {
		cancelled := transcode.CancelAudioRender(fileID.String(), req.AudioKbps)
		log.Printf("downloads: cancel requested file=%s audio_kbps=%d render_cancelled=%v",
			fileID, req.AudioKbps, cancelled)
		c.JSON(http.StatusOK, gin.H{"cancelled": cancelled})
		return
	}

	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, _ := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	caps := req.capabilities()
	variant := downloadVariant(req.MaxHeight, req.AudioLang, caps, info, filePath)

	cancelled := transcode.CancelDownloadRender(fileID.String(), variant)
	log.Printf("downloads: cancel requested file=%s max_height=%d lang=%q render_cancelled=%v",
		fileID, variant.MaxHeight, variant.AudioLang, cancelled)
	c.JSON(http.StatusOK, gin.H{"cancelled": cancelled})
}

func (s *Server) downloadStatus(c *gin.Context) {
	fileID, filePath, ok := s.resolveDownloadFile(c, c.Param("media_file_id"))
	if !ok {
		return
	}

	// The variant needs the default-track language to build the same cache key prepare used
	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, _ := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	caps := clientCapabilitiesFromQuery(c)

	kbps, compat := downloadAudioRendition(parseAudioKbps(c.Query("audio_kbps")), info, filePath, caps)
	if kbps > 0 && (mediatype.IsAudioFile(filePath) || (info != nil && isAudioOnlyInfo(info))) {
		switch state := s.resolveAudioVariant(c, fileID, filePath, kbps, info, false, compat); state.mode {
		case audioVariantReady:
			c.JSON(http.StatusOK, gin.H{"status": "ready", "progress": 100, "size_bytes": state.sizeBytes, "container": "m4a"})
		case audioVariantOriginal:
			container := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
			c.JSON(http.StatusOK, gin.H{"status": "ready", "progress": 100, "source": "original", "container": container})
		case audioVariantProcessing:
			render := transcode.AudioRenditionProgress(s.downloadBaseDir(), fileID.String(), kbps, state.duration)
			c.JSON(http.StatusOK, gin.H{"status": "processing", "progress": render.Percent, "speed": render.Speed})
		case audioVariantBackoff:
			c.JSON(http.StatusOK, gin.H{
				"status":              "failed",
				"progress":            0,
				"reason":              "transcode failed recently, in retry back-off",
				"retry_after_seconds": int(state.retryAfter.Seconds()),
			})
		default:
			c.JSON(http.StatusOK, gin.H{"status": "none", "progress": 0})
		}
		return
	}

	// Every video answer lists the subtitles, so a phone whose render was pruned since can still fetch the WebVTT files it lacks
	subs := downloadSubtitles(fileID, filePath, info)
	variant := downloadVariant(maxHeightParam(c.Query("max_height")), c.Query("audio_lang"), caps, info, filePath)
	if downloadUsesOriginal(filePath, info, variant, caps) {
		container := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
		c.JSON(http.StatusOK, gin.H{"status": "ready", "progress": 100, "source": "original", "container": container, "subtitles": subs})
		return
	}

	if _, size, ready := transcode.DownloadReady(s.downloadBaseDir(), fileID.String(), filePath, variant); ready {
		c.JSON(http.StatusOK, gin.H{"status": "ready", "progress": 100, "size_bytes": size, "container": "mp4", "subtitles": subs})
		return
	}
	if transcode.DownloadInProgress(fileID.String(), variant) {
		var duration float64
		if info != nil {
			duration = info.Duration
		}
		render := transcode.DownloadProgressStatus(s.downloadBaseDir(), fileID.String(), variant, duration)
		c.JSON(http.StatusOK, gin.H{"status": "processing", "progress": render.Percent, "speed": render.Speed, "subtitles": subs})
		return
	}
	if retryAfter := transcode.DownloadRetryAfter(s.downloadBaseDir(), fileID.String(), variant); retryAfter > 0 {
		c.JSON(http.StatusOK, gin.H{
			"status":              "failed",
			"progress":            0,
			"reason":              "transcode failed recently, in retry back-off",
			"retry_after_seconds": int(retryAfter.Seconds()),
			"subtitles":           subs,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "none", "progress": 0, "subtitles": subs})
}
