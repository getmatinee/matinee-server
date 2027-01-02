// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stream sessions, from token issuance and the direct-play or HLS decision to playlist, segment and raw-file serving

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/stream"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var qualityHeights = map[string]int{
	"original": 0,
	"auto":     0,
	"2160p":    2160,
	"1080p":    1080,
	"720p":     720,
	"480p":     480,
	"360p":     360,
}

// Zero serves the original
var audioQualityKbps = map[string]int{
	"original": 0,
	"auto":     0,
	"high":     320,
	"medium":   192,
	"low":      128,
}

var losslessAudioExts = map[string]bool{".flac": true, ".wav": true}

// The highest rendition rate, for clients that cannot decode the original audio and asked for no lower quality
const compatAudioKbps = 320

// Lossless sources always transcode, lossy ones only when well above the target, and nothing is ever upscaled
func shouldTranscodeAudio(sourceBitrate, targetKbps int, ext string) bool {
	if targetKbps <= 0 {
		return false
	}
	if losslessAudioExts[strings.ToLower(ext)] {
		return true
	}
	return sourceBitrate > (targetKbps+32)*1000
}

// start_time is ignored, since the player seeks to the resume position itself
type streamSessionRequest struct {
	MediaFileID       string `json:"media_file_id" binding:"required"`
	Quality           string `json:"quality"`
	PreviousAttemptID string `json:"previous_attempt_id"`
	ForceHLS          bool   `json:"force_hls"`

	AudioTrackIndex    *int     `json:"audio_track_index"`
	SwitchesAudio      bool     `json:"switches_audio"`
	VideoCodecs        []string `json:"video_codecs"`
	AudioCodecs        []string `json:"audio_codecs"`
	Containers         []string `json:"containers"`
	HLSAudioCodecs     []string `json:"hls_audio_codecs"`
	VideoLimits        []string `json:"video_limits"`
	SubtitleTrackIndex *int     `json:"subtitle_track_index"`
}

// Clients branch on Format, which stays "mp4" for every direct play. Container holds the real one
type streamSessionResponse struct {
	SessionID        string               `json:"session_id,omitempty"`
	URL              string               `json:"url"`
	Format           string               `json:"format"`
	Container        string               `json:"container,omitempty"`
	Duration         *int                 `json:"duration,omitempty"`
	SourceHeight     int                  `json:"source_height,omitempty"`
	ExpiresAt        time.Time            `json:"expires_at"`
	AttemptID        string               `json:"attempt_id,omitempty"`
	Subtitles        []directPlaySubtitle `json:"subtitles,omitempty"`
	Chapters         []transcode.Chapter  `json:"chapters,omitempty"`
	SubtitleOffsetMs *int                 `json:"subtitle_offset_ms,omitempty"`
	DamagedAtSeconds *int                 `json:"damaged_at_seconds,omitempty"`
}

func sourceHeight(info *transcode.MediaInfo) int {
	if info == nil {
		return 0
	}
	if video := info.PrimaryVideo(); video != nil {
		return video.QualityHeight()
	}
	return 0
}

// Clients that draw their own cues read vtt_url, the whole track in one WebVTT file, while url is what a native player loads
type directPlaySubtitle struct {
	Index    int    `json:"index"`
	Language string `json:"language"`
	Title    string `json:"title"`
	Forced   bool   `json:"forced"`
	Default  bool   `json:"default"`
	URL      string `json:"url"`
	VTTURL   string `json:"vtt_url,omitempty"`
}

// Bitmap tracks are left out because only a burn-in can show them, and the index stays the rendition's own. Without vttURL the entries carry no vtt_url
func textSubtitles(subs []transcode.SubtitleRendition, url, vttURL func(index int) string) []directPlaySubtitle {
	out := make([]directPlaySubtitle, 0, len(subs))
	for i, sub := range subs {
		if sub.BurnIn {
			continue
		}
		entry := directPlaySubtitle{
			Index: i, Language: sub.Language, Title: sub.Name, Forced: sub.Forced, Default: sub.Default, URL: url(i),
		}
		if vttURL != nil {
			entry.VTTURL = vttURL(i)
		}
		out = append(out, entry)
	}
	return out
}

type streamTokenClaims struct {
	FileID            string  `json:"file_id"`
	SessionID         string  `json:"session_id"`
	UserID            string  `json:"user_id"`
	AuthSessionID     string  `json:"auth_session_id,omitempty"`
	DeviceTokenID     string  `json:"device_token_id,omitempty"`
	MaxHeight         int     `json:"max_height,omitempty"`
	MaxKbps           int     `json:"max_kbps,omitempty"`
	SegDur            float64 `json:"seg_dur,omitempty"`
	DeviceID          string  `json:"device_id,omitempty"`
	AudioKbps         int     `json:"audio_kbps,omitempty"`
	AudioStreamIndex  *int    `json:"audio_stream_index,omitempty"`
	BurnSubtitleIndex *int    `json:"burn_subtitle_index,omitempty"`
	AudioCopy         string  `json:"audio_copy,omitempty"`
	ForceEncode       bool    `json:"force_encode,omitempty"`
	Reason            string  `json:"reason,omitempty"`
	ReasonCodec       string  `json:"reason_codec,omitempty"`
	Purpose           string  `json:"purpose,omitempty"`
	jwt.RegisteredClaims
}

func (s *Server) createStreamSession(c *gin.Context) {
	var req streamSessionRequest
	if !bindJSON(c, &req) {
		return
	}

	fileID, err := s.parseCurrentFile(c, req.MediaFileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media_file_id"})
		return
	}

	userID, _ := c.Get("user_id")
	userIDStr, _ := userID.(string)

	if !s.requestCanPlayMediaFile(c, fileID) {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	startedAt := time.Now()
	allowed, err := s.resumePlayback(c.Request.Context(), userIDStr, fileID.String())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check playback state"})
		return
	}
	if !allowed {
		jsonError(c, http.StatusForbidden, ErrStoppedByAdmin, "Playback was stopped by an administrator")
		return
	}
	if req.PreviousAttemptID != "" {
		if _, ok := s.streamPlaybackAttempt(c, userIDStr, fileID.String(), req.PreviousAttemptID); !ok {
			return
		}
	}

	finish := s.beginStreamRequest(c, userIDStr, fileID.String())
	if finish == nil {
		return
	}
	defer finish()

	filePath, err := s.openableMediaFile(c.Request.Context(), fileID)
	if err != nil {
		respondMediaFileError(c, err)
		return
	}
	size, sizeErr := remotemedia.Size(filePath)
	if sizeErr != nil {
		respondMediaFileError(c, errMediaFileMissing)
		return
	}

	quality := strings.ToLower(strings.TrimSpace(req.Quality))
	askedHeight := qualityHeights[quality]
	maxHeight := s.effectiveMaxHeight(askedHeight)

	var durationPtr *int
	var dur sql.NullInt32
	var extra bool
	if err := s.db.QueryRow(`SELECT duration_seconds, is_extra FROM playable_files WHERE id = $1`, fileID).Scan(&dur, &extra); err == nil && dur.Valid {
		v := int(dur.Int32)
		durationPtr = &v
	}

	expiresAt := startedAt.Add(streamTokenLifetime)
	deviceID, _ := requestDeviceID(c)

	audioKbps := audioQualityKbps[quality]

	// With an obstacle the client cannot decode the original, so the request waits for the rendition
	directAudio := func(info *transcode.MediaInfo, obstacle, codec string) {
		compat := obstacle != ""
		appliedKbps := 0
		kbps := audioKbps
		if compat && kbps == 0 {
			kbps = compatAudioKbps
		}
		if kbps > 0 {
			// Missing renditions render in the background while the original is served this once
			state := s.resolveAudioVariant(c, fileID, filePath, kbps, info, true, compat)
			switch {
			case state.mode == audioVariantReady:
				appliedKbps = kbps
			case state.mode == audioVariantOriginal:
			case compat && state.mode == audioVariantUnavailable:
				writeTranscoderBusy(c)
				return
			case compat && state.mode == audioVariantProcessing && s.awaitAudioRendition(c.Request.Context(), fileID, filePath, kbps):
				appliedKbps = kbps
			case compat:
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "audio_transcode_pending"})
				return
			}
		}
		claims := streamTokenClaims{
			FileID:        fileID.String(),
			UserID:        userIDStr,
			AuthSessionID: c.GetString("session_id"),
			DeviceTokenID: c.GetString("device_token_id"),
			DeviceID:      deviceID,
			AudioKbps:     appliedKbps,
		}
		if appliedKbps > 0 {
			claims.Reason, claims.ReasonCodec = obstacle, codec
			if !compat {
				claims.Reason = reasonQuality
			}
		}
		token, err := s.signStreamToken(claims, startedAt)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not sign token"})
			return
		}
		attempt, ok := s.streamPlaybackAttempt(c, userIDStr, fileID.String(), req.PreviousAttemptID)
		if !ok {
			return
		}
		s.streamModes.note(claims.streamKey(), notedStream{mode: directStream(&claims, info, size)})
		c.JSON(http.StatusOK, streamSessionResponse{
			URL:       fmt.Sprintf("/api/stream/play?token=%s", token),
			Format:    "audio",
			Duration:  durationPtr,
			ExpiresAt: expiresAt,
			AttemptID: attempt,
		})
	}

	caps := transcode.NewClientCapabilities(req.VideoCodecs, req.AudioCodecs, req.Containers).WithVideoLimits(req.VideoLimits)

	// Clients that negotiated audio codecs are judged on what the file really holds, so it gets probed
	if mediatype.IsAudioFile(filePath) && !caps.NegotiatesAudio() && req.SubtitleTrackIndex == nil {
		directAudio(nil, "", "")
		return
	}

	// One probe feeds the direct-play checks and the transcode session alike
	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, probeErr := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	var burnSubtitleIndex *int
	if req.SubtitleTrackIndex != nil {
		if !s.currentTranscodingSettings().SubtitleBurnInEnabled() {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "subtitle_burn_in_disabled"})
			return
		}
		// Probe failures are the server's fault, so they must not read as a bad track
		if probeErr != nil {
			s.logDebug("burn-in refused for %s because the probe failed: %v", filePath, probeErr)
			writeTranscoderBusy(c)
			return
		}
		burnSubtitleIndex = resolveBurnSubtitleIndex(info, req.SubtitleTrackIndex)
		if burnSubtitleIndex == nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "subtitle_track_unavailable"})
			return
		}
	}

	if probeErr == nil && isAudioOnlyInfo(info) {
		obstacle, codec := transcode.DirectPlayAudioObstacle(info, filePath, caps)
		directAudio(info, obstacle, codec)
		return
	}
	if probeErr != nil && mediatype.IsAudioFile(filePath) {
		directAudio(nil, "", "")
		return
	}

	// Trailers need no seek previews, and their sheets would be swept with every cleanup since no media file owns them
	if probeErr == nil && info.PrimaryVideo() != nil && !extra {
		s.armTrickplay(fileID, filePath, info.Duration)
	}

	// Browsers only play the default track of a file, so an audio wish forces HLS unless the player switches tracks itself
	wantsSpecificAudio := req.AudioTrackIndex != nil && !req.SwitchesAudio
	transcoding := s.currentTranscodingSettings()
	maxKbps := transcoding.MaxRemoteBitrateKbps
	var reason, reasonCodec string
	if probeErr == nil {
		reason, reasonCodec = directPlayRules{
			burnsSubtitle:   burnSubtitleIndex != nil,
			deviceFailed:    req.ForceHLS,
			wantsAudioTrack: wantsSpecificAudio,
			askedHeight:     askedHeight,
			maxHeight:       maxHeight,
			maxKbps:         directPlayBitrateCap(transcoding),
		}.obstacle(info, filePath, size, caps)
	}
	if probeErr == nil && reason == "" {
		claims := streamTokenClaims{
			FileID:        fileID.String(),
			UserID:        userIDStr,
			AuthSessionID: c.GetString("session_id"),
			DeviceTokenID: c.GetString("device_token_id"),
			DeviceID:      deviceID,
		}
		token, err := s.signStreamToken(claims, startedAt)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not sign token"})
			return
		}
		directSubtitle := func(i int) string {
			return fmt.Sprintf("/api/stream/subtitle?token=%s&idx=%d", token, i)
		}
		subtitles := textSubtitles(transcode.BuildSubtitleRenditions(info, filePath), directSubtitle, directSubtitle)
		attempt, ok := s.streamPlaybackAttempt(c, userIDStr, fileID.String(), req.PreviousAttemptID)
		if !ok {
			return
		}
		s.streamModes.note(claims.streamKey(), notedStream{mode: directStream(&claims, info, size)})
		offset := s.subtitleOffsetOf(userIDStr, fileID)
		c.JSON(http.StatusOK, streamSessionResponse{
			URL:              fmt.Sprintf("/api/stream/play?token=%s", token),
			Format:           "mp4",
			Container:        transcode.ContainerToken(info, filePath),
			Duration:         durationPtr,
			SourceHeight:     sourceHeight(info),
			ExpiresAt:        expiresAt,
			Subtitles:        subtitles,
			AttemptID:        attempt,
			Chapters:         transcode.ShownChapters(info.Chapters),
			SubtitleOffsetMs: &offset,
			DamagedAtSeconds: s.knownDamageSeconds(filePath),
		})
		return
	}

	audioStreamIndex := s.resolveAudioStreamIndex(fileID, req.AudioTrackIndex)
	audioCopy := s.hlsAudioCopyCodec(info, caps.WithHLSAudio(req.HLSAudioCodecs))
	if req.ForceHLS {
		audioCopy = ""
	}
	sess, err := s.transcoder.CreateSession(c.Request.Context(), transcode.SessionOptions{
		FileID:            fileID.String(),
		InputPath:         filePath,
		MaxHeight:         maxHeight,
		MaxBitrateKbps:    maxKbps,
		UserID:            userIDStr,
		Info:              info,
		AudioStreamIndex:  audioStreamIndex,
		BurnSubtitleIndex: burnSubtitleIndex,
		AudioCopy:         audioCopy,
		ForceEncode:       req.ForceHLS,
	})
	if err != nil {
		if errors.Is(err, ffmpegrun.ErrBusy) || errors.Is(err, transcode.ErrManagerClosed) {
			writeTranscoderBusy(c)
			return
		}
		logbuffer.Logf("warn", "stream", "Could not start a session for %s at quality %q: %v", filePath, quality, err)
		jsonError(c, http.StatusInternalServerError, ErrTranscodeFailed, "Could not start transcode session")
		return
	}

	claims := streamTokenClaims{
		FileID:            fileID.String(),
		SessionID:         sess.ID,
		UserID:            userIDStr,
		AuthSessionID:     c.GetString("session_id"),
		DeviceTokenID:     c.GetString("device_token_id"),
		DeviceID:          deviceID,
		MaxHeight:         maxHeight,
		MaxKbps:           maxKbps,
		SegDur:            sess.SegmentDuration,
		AudioStreamIndex:  audioStreamIndex,
		BurnSubtitleIndex: burnSubtitleIndex,
		AudioCopy:         audioCopy,
		ForceEncode:       req.ForceHLS,
		Reason:            reason,
		ReasonCodec:       reasonCodec,
	}
	token, err := s.signStreamToken(claims, startedAt)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not sign token"})
		return
	}

	if durationPtr == nil && sess.Duration > 0 {
		v := int(sess.Duration)
		durationPtr = &v
	}

	attempt, ok := s.streamPlaybackAttempt(c, userIDStr, fileID.String(), req.PreviousAttemptID)
	if !ok {
		s.transcoder.Remove(sess.ID)
		return
	}
	s.noteSessionStream(&claims, sess)
	subtitles := textSubtitles(sess.Subtitles, func(i int) string {
		return sessionSubtitleURL(sess.ID, i, "index.m3u8", token)
	}, func(i int) string {
		return sessionSubtitleURL(sess.ID, i, wholeSubtitleTrack, token)
	})
	offset := s.subtitleOffsetOf(userIDStr, fileID)
	c.JSON(http.StatusOK, streamSessionResponse{
		SessionID:        sess.ID,
		URL:              fmt.Sprintf("/api/stream/%s/master.m3u8?token=%s", sess.ID, token),
		Format:           "hls",
		Duration:         durationPtr,
		SourceHeight:     sourceHeight(info),
		ExpiresAt:        expiresAt,
		AttemptID:        attempt,
		Subtitles:        subtitles,
		Chapters:         transcode.ShownChapters(sess.Info.Chapters),
		SubtitleOffsetMs: &offset,
		DamagedAtSeconds: s.knownDamageSeconds(sess.InputPath),
	})
}

func (s *Server) knownDamageSeconds(path string) *int {
	if s.transcoder == nil {
		return nil
	}
	at, damaged := s.transcoder.KnownDamage(path)
	if !damaged {
		return nil
	}
	seconds := int(at)
	return &seconds
}

// Absent or unknown indexes yield nil, leaving the source's default track in charge rather than failing the request
func (s *Server) resolveAudioStreamIndex(fileID uuid.UUID, trackIndex *int) *int {
	if trackIndex == nil {
		return nil
	}
	var index int
	err := s.db.QueryRow(
		`SELECT track_index FROM media_audio_tracks WHERE media_file_id = $1 AND track_index = $2`,
		fileID, *trackIndex).Scan(&index)
	if err != nil {
		return nil
	}
	return &index
}

// Only bitmap tracks qualify for burn-in, because a text track reaches the player as WebVTT
func resolveBurnSubtitleIndex(info *transcode.MediaInfo, trackIndex *int) *int {
	if trackIndex == nil || info == nil || info.PrimaryVideo() == nil {
		return nil
	}
	for _, st := range info.SubtitleStreams() {
		if st.Index == *trackIndex && transcode.IsBitmapSubtitle(st.CodecName) {
			index := st.Index
			return &index
		}
	}
	return nil
}

func (s *Server) signStreamToken(claims streamTokenClaims, startedAt time.Time) (string, error) {
	claims.Purpose = tokenPurposeStream
	claims.RegisteredClaims = jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(startedAt.Add(streamTokenLifetime)),
		IssuedAt:  jwt.NewNumericDate(startedAt),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(s.config.JWTSecret))
}

func (s *Server) parseStreamToken(tokenString string) (*streamTokenClaims, error) {
	claims := &streamTokenClaims{}
	if !s.parseJWT(tokenString, claims) || claims.Purpose != tokenPurposeStream {
		return nil, errors.New("invalid stream token")
	}
	return claims, nil
}

// Switched off through TRANSCODE_HLS_AUDIO_COPY, every HLS session carries AAC
func (s *Server) hlsAudioCopyCodec(info *transcode.MediaInfo, caps transcode.ClientCapabilities) string {
	if !s.config.TranscodeHLSAudioCopy {
		return ""
	}
	return transcode.HLSAudioCopyCodec(info, caps)
}

// Rebuilds a reaped or lost transcode session from a valid stream token, which carries the file and max height
func (s *Server) resurrectStreamSession(c *gin.Context, claims *streamTokenClaims, sessionID string) (*transcode.Session, error) {
	fileID, err := uuid.Parse(claims.FileID)
	if err != nil {
		return nil, err
	}
	filePath, err := s.openableMediaFile(c.Request.Context(), fileID)
	if err != nil {
		return nil, err
	}
	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, err := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	if err != nil {
		return nil, err
	}
	// The client holds playlists built for the token's ladder and grid, so current admin settings must not apply
	sess, err := s.transcoder.ResurrectSession(c.Request.Context(), sessionID, transcode.SessionOptions{
		FileID:            claims.FileID,
		InputPath:         filePath,
		MaxHeight:         claims.MaxHeight,
		MaxBitrateKbps:    claims.MaxKbps,
		SegmentDuration:   claims.SegDur,
		UserID:            claims.UserID,
		Info:              info,
		AudioStreamIndex:  claims.AudioStreamIndex,
		BurnSubtitleIndex: claims.BurnSubtitleIndex,
		AudioCopy:         claims.AudioCopy,
		ForceEncode:       claims.ForceEncode,
	})
	if err != nil {
		return nil, err
	}
	log.Printf("stream: resurrected session %s (file=%s max_height=%d)", sessionID, claims.FileID, claims.MaxHeight)
	s.noteSessionStream(claims, sess)
	return sess, nil
}

func (s *Server) deleteStreamSession(c *gin.Context) {
	sessionID := c.Param("sessionId")
	// Foreign sessions answer 404, not 403, so a guessed id is never confirmed
	if sess, ok := s.transcoder.Get(sessionID); ok && sess.UserID != "" && !isAdminContext(c) {
		userID, _ := c.Get("user_id")
		userIDStr, _ := userID.(string)
		if userIDStr != sess.UserID {
			c.JSON(http.StatusNotFound, gin.H{"error": "Session not found or expired"})
			return
		}
	}
	s.transcoder.Remove(sessionID)
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}

// Direct play passes no session id, and its token must not name one either
func (s *Server) streamRequestClaims(c *gin.Context, sessionID string) (*streamTokenClaims, bool) {
	tokenString := c.Query("token")
	if tokenString == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Token required"})
		return nil, false
	}
	claims, err := s.parseStreamToken(tokenString)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		return nil, false
	}
	if claims.SessionID != sessionID {
		// An HLS session token must not double as a raw-file download, since it may carry a quality cap
		if sessionID == "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Token not valid for direct play"})
		} else {
			c.JSON(http.StatusForbidden, gin.H{"error": "Token does not match session"})
		}
		return nil, false
	}
	return claims, s.admitStreamClaims(c, claims)
}

// Revoked access also ends the HLS session the token names, so its encoder stops at once
func (s *Server) admitStreamClaims(c *gin.Context, claims *streamTokenClaims) bool {
	if !s.streamAccessStillValid(claims) {
		if claims.SessionID != "" {
			s.transcoder.Remove(claims.SessionID)
		}
		if fileID, err := uuid.Parse(claims.FileID); err == nil {
			if _, err := s.getMediaFilePath(fileID); errors.Is(err, errMediaFileMissing) {
				respondMediaFileError(c, err)
				return false
			}
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "Stream access revoked"})
		return false
	}
	return s.authorizePlaybackToken(c, claims)
}

func (s *Server) serveStreamResource(c *gin.Context) {
	sessionID := c.Param("sessionId")
	resource := strings.TrimPrefix(c.Param("resource"), "/")
	claims, ok := s.streamRequestClaims(c, sessionID)
	if !ok {
		return
	}
	tokenString := c.Query("token")
	finish := s.beginStreamRequest(c, claims.UserID, claims.FileID)
	if finish == nil {
		return
	}
	defer finish()

	sess, ok := s.transcoder.Get(sessionID)
	if !ok || sess.IsClosed() {
		// The still-valid token proves file and user, and the segment layout is deterministic, so a 404 is avoidable
		resurrected, err := s.resurrectStreamSession(c, claims, sessionID)
		if err != nil {
			s.logDebug("stream: could not resurrect session %s: %v", sessionID, err)
			// Saturation is temporary, so the player retries instead of aborting on a 404
			if errors.Is(err, ffmpegrun.ErrBusy) || errors.Is(err, transcode.ErrManagerClosed) {
				writeTranscoderBusy(c)
				return
			}
			if errors.Is(err, errMediaFileMissing) || errors.Is(err, errMediaFileUnreadable) {
				respondMediaFileError(c, err)
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "Session not found or expired"})
			return
		}
		sess = resurrected
	}
	if claims.FileID != sess.FileID {
		c.JSON(http.StatusForbidden, gin.H{"error": "Token does not match file"})
		return
	}
	sess.Touch()

	if resource == "master.m3u8" {
		s.writePlaylist(c, stream.BuildMaster(sess, tokenString, subtitleOffsetQuery(c)))
		return
	}

	parts := strings.SplitN(resource, "/", 2)
	if len(parts) != 2 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Unknown resource"})
		return
	}
	group, file := parts[0], parts[1]
	ctx := c.Request.Context()

	switch {
	case strings.HasPrefix(group, "v"):
		variantIdx, err := strconv.Atoi(strings.TrimPrefix(group, "v"))
		if err != nil || variantIdx < 0 || variantIdx >= len(sess.Variants) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown variant"})
			return
		}
		if file == "index.m3u8" {
			s.writePlaylist(c, stream.BuildVideoMedia(sess, tokenString))
			return
		}
		segIdx, ok := parseSegmentIndex(file, ".ts")
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown segment"})
			return
		}
		path, err := sess.EnsureVideoSegment(ctx, variantIdx, segIdx)
		if err != nil {
			s.writeSegmentError(c, sess, resource, err)
			return
		}
		sess.NoteServedVariant(variantIdx)
		s.serveSegment(c, path)
		return

	case strings.HasPrefix(group, "a"):
		audioIdx, err := strconv.Atoi(strings.TrimPrefix(group, "a"))
		if err != nil || audioIdx < 0 || audioIdx >= len(sess.Audios) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown audio rendition"})
			return
		}
		if file == "index.m3u8" {
			s.writePlaylist(c, stream.BuildAudioMedia(sess, tokenString))
			return
		}
		segIdx, ok := parseSegmentIndex(file, ".ts")
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown segment"})
			return
		}
		// The bound stays above the writer's own segment deadline, so a failure reports what the encoder said
		audioCtx, cancelAudio := context.WithTimeout(ctx, transcode.SegmentWaitTimeout+10*time.Second)
		path, err := sess.EnsureAudioSegment(audioCtx, audioIdx, segIdx)
		cancelAudio()
		if err != nil {
			s.writeSegmentError(c, sess, resource, err)
			return
		}
		s.serveSegment(c, path)
		return

	case strings.HasPrefix(group, "s"):
		subIdx, err := strconv.Atoi(strings.TrimPrefix(group, "s"))
		if err != nil || subIdx < 0 || subIdx >= len(sess.Subtitles) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown subtitle"})
			return
		}
		if file == "index.m3u8" {
			s.writePlaylist(c, stream.BuildSubtitleMedia(sess, tokenString, subtitleOffsetQuery(c)))
			return
		}
		if file == wholeSubtitleTrack {
			s.serveSessionSubtitleTrack(c, sess, subIdx)
			return
		}
		segIdx, ok := parseSegmentIndex(file, ".vtt")
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown resource"})
			return
		}
		start, end, windowErr := stream.SegmentWindow(sess.SubtitleSegmentDurations(), segIdx)
		if windowErr != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Unknown segment"})
			return
		}
		path, err := sess.EnsureSubtitle(ctx, subIdx)
		if err != nil {
			if errors.Is(err, transcode.ErrSessionClosed) {
				c.JSON(http.StatusNotFound, gin.H{"error": "Session not found or expired"})
				return
			}
			s.logDebug("subtitle %s extraction failed: %v", group, err)
			writeSubtitleUnavailable(c, err)
			return
		}
		// The whole track is extracted once and cached, and each segment is a window cut out of it
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			writeSubtitleUnavailable(c, readErr)
			return
		}
		c.Header("Content-Type", "text/vtt")
		c.Header("Cache-Control", "public, max-age=3600")
		shifted := stream.ShiftWebVTT(string(body), float64(subtitleOffsetQuery(c))/1000)
		c.String(http.StatusOK, stream.SliceWebVTT(shifted, start, end))
		return
	}

	c.JSON(http.StatusNotFound, gin.H{"error": "Unknown resource"})
}

// The player is told when to come back, which is the whole of the failed track's back-off
func writeSubtitleUnavailable(c *gin.Context, err error) {
	retryAfter := time.Second
	var failure *transcode.SubtitleFailure
	if errors.As(err, &failure) && failure.RetryAfter > retryAfter {
		retryAfter = failure.RetryAfter
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not load subtitles"})
}

const wholeSubtitleTrack = "track.vtt"

func sessionSubtitleURL(sessionID string, index int, file, token string) string {
	return fmt.Sprintf("/api/stream/%s/s%d/%s?token=%s", sessionID, index, file, token)
}

// Long enough for a sidecar file or a small source to answer in one request, short of a reverse proxy's read timeout
var subtitleTrackWait = 20 * time.Second

// The same cached extraction the segments are cut from, served whole for a client that draws its own cues
func (s *Server) serveSessionSubtitleTrack(c *gin.Context, sess *transcode.Session, subIdx int) {
	// The wait ends by cancel rather than deadline, because the first caller's deadline bounds the extraction itself
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	timer := time.AfterFunc(subtitleTrackWait, cancel)
	defer timer.Stop()
	path, err := sess.EnsureSubtitle(ctx, subIdx)
	if errors.Is(err, transcode.ErrSessionClosed) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Session not found or expired"})
		return
	}
	var body []byte
	if err == nil {
		body, err = os.ReadFile(path)
	}
	if err != nil {
		s.logDebug("subtitle track s%d of session %s: %v", subIdx, sess.ID, err)
		writeSubtitleTrackError(c, err)
		return
	}
	c.Header("Cache-Control", "private, max-age=3600")
	c.Data(http.StatusOK, "text/vtt; charset=utf-8", []byte(stream.ShiftWebVTT(string(body), float64(subtitleOffsetQuery(c))/1000)))
}

// Final for a track whose extraction failed and is backing off, otherwise the client is asked back in a few seconds
func writeSubtitleTrackError(c *gin.Context, err error) {
	c.Header("Cache-Control", "no-store")
	var failure *transcode.SubtitleFailure
	if errors.As(err, &failure) && failure.RetryAfter > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "subtitle_conversion_failed"})
		return
	}
	c.Header("Retry-After", "3")
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not load subtitles"})
}

// Final, so a player that buffers past the last frame stops asking instead of waiting out the segment timeout
func writeSegmentPastEnd(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusNotFound, gin.H{"error": "Segment lies past the end of the track"})
}

func writeTranscoderBusy(c *gin.Context) {
	c.Header("Retry-After", "1")
	c.Header("Cache-Control", "no-store")
	jsonError(c, http.StatusServiceUnavailable, ErrServerBusy, "The transcoder is busy")
}

// Slow segments are worth another request, while a source that is gone, unreadable or broken is not
func (s *Server) writeSegmentError(c *gin.Context, sess *transcode.Session, resource string, err error) {
	switch {
	case errors.Is(err, transcode.ErrSessionClosed):
		c.JSON(http.StatusNotFound, gin.H{"error": "Session not found or expired"})
		return
	case errors.Is(err, transcode.ErrSegmentPastEnd):
		writeSegmentPastEnd(c)
		return
	case errors.Is(err, transcode.ErrSourceDamaged):
		at, _ := s.transcoder.KnownDamage(sess.InputPath)
		c.Header("Cache-Control", "no-store")
		jsonError(c, http.StatusUnprocessableEntity, ErrFileDamaged, "The file is damaged or incomplete", gin.H{"at_seconds": int(at)})
		return
	case errors.Is(err, transcode.ErrStorageFull):
		if sess.NoteFailure() {
			logbuffer.Logf("error", "stream", "Session %s cannot write %s, the disk of the transcode cache is full: %v", sess.ID, resource, err)
		}
		c.Header("Cache-Control", "no-store")
		jsonError(c, http.StatusInsufficientStorage, ErrStorageFull, "No space left to convert this video")
		return
	case errors.Is(err, ffmpegrun.ErrBusy), errors.Is(err, transcode.ErrSegmentTimeout), errors.Is(err, context.DeadlineExceeded):
		s.logDebug("stream: %s of session %s is not ready: %v", resource, sess.ID, err)
		writeTranscoderBusy(c)
		return
	case c.Request.Context().Err() != nil:
		return
	}
	if fileID, parseErr := uuid.Parse(sess.FileID); parseErr == nil {
		if _, fileErr := s.openableMediaFile(c.Request.Context(), fileID); fileErr != nil {
			respondMediaFileError(c, fileErr)
			return
		}
	}
	if sess.NoteFailure() {
		logbuffer.Logf("warn", "stream", "Session %s cannot produce %s from %s: %v", sess.ID, resource, sess.InputPath, err)
	}
	c.Header("Cache-Control", "no-store")
	jsonError(c, http.StatusInternalServerError, ErrTranscodeFailed, "Segment transcode failed")
}

func (s *Server) writePlaylist(c *gin.Context, body string) {
	c.Header("Content-Type", "application/vnd.apple.mpegurl")
	c.Header("Cache-Control", "no-cache")
	c.String(http.StatusOK, body)
}

func (s *Server) serveSegment(c *gin.Context, path string) {
	c.Header("Content-Type", "video/mp2t")
	c.Header("Cache-Control", "public, max-age=3600")
	c.File(path)
}

func parseSegmentIndex(file, ext string) (int, bool) {
	if !strings.HasSuffix(file, ext) {
		return 0, false
	}
	name := strings.TrimSuffix(file, ext)
	name = strings.TrimPrefix(name, "seg-")
	idx, err := strconv.Atoi(name)
	if err != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}

// Zero when the admin left the cap on the transcode ladder only
func directPlayBitrateCap(settings models.TranscodingSettings) int {
	if !settings.DirectPlayBitrateCap {
		return 0
	}
	return settings.MaxRemoteBitrateKbps
}

func isAudioOnlyInfo(info *transcode.MediaInfo) bool {
	return info.PrimaryVideo() == nil && len(info.AudioStreams()) > 0
}

func (s *Server) playStream(c *gin.Context) {
	claims, ok := s.streamRequestClaims(c, "")
	if !ok {
		return
	}
	finish := s.beginStreamRequest(c, claims.UserID, claims.FileID)
	if finish == nil {
		return
	}
	defer finish()

	fileID, err := uuid.Parse(claims.FileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file reference"})
		return
	}
	filePath, err := s.openableMediaFile(c.Request.Context(), fileID)
	if err != nil {
		respondMediaFileError(c, err)
		return
	}
	s.noteDirectStream(c.Request.Context(), claims, filePath)
	// Pruned renditions silently degrade to the original file
	if claims.AudioKbps > 0 {
		if path, _, ready := transcode.AudioRenditionReady(s.downloadBaseDir(), claims.FileID, filePath, claims.AudioKbps); ready {
			s.serveFileRange(c, path)
			return
		}
	}
	s.serveFileRange(c, filePath)
}

// The track list is rebuilt exactly as the stream session built it, so idx still selects the advertised track
func (s *Server) serveDirectSubtitle(c *gin.Context) {
	claims, ok := s.streamRequestClaims(c, "")
	if !ok {
		return
	}
	fileID, err := uuid.Parse(claims.FileID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file reference"})
		return
	}
	filePath, err := s.openableMediaFile(c.Request.Context(), fileID)
	if err != nil {
		respondMediaFileError(c, err)
		return
	}
	sub, ok := textSubtitleRendition(c, filePath, c.Query("idx"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	out, err := s.transcoder.ExtractSubtitleVTT(ctx, filePath, sub)
	if err != nil {
		s.logDebug("direct-play subtitle %s of %s failed: %v", c.Query("idx"), filePath, err)
		writeSubtitleTrackError(c, err)
		return
	}
	c.Header("Cache-Control", "private, max-age=3600")
	c.Data(http.StatusOK, "text/vtt; charset=utf-8", []byte(stream.ShiftWebVTT(string(out), float64(subtitleOffsetQuery(c))/1000)))
}

// The index numbers the BuildSubtitleRenditions list that every subtitle list a client receives is built from. Writes the 404 itself
func textSubtitleRendition(c *gin.Context, filePath, rawIndex string) (transcode.SubtitleRendition, bool) {
	probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
	info, probeErr := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	cancelProbe()
	if probeErr != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Subtitle not found"})
		return transcode.SubtitleRendition{}, false
	}
	idx, err := strconv.Atoi(rawIndex)
	subs := transcode.BuildSubtitleRenditions(info, filePath)
	if err != nil || idx < 0 || idx >= len(subs) || subs[idx].BurnIn {
		c.JSON(http.StatusNotFound, gin.H{"error": "Subtitle not found"})
		return transcode.SubtitleRendition{}, false
	}
	return subs[idx], true
}

var (
	errMediaFileMissing    = errors.New("media file is not in storage")
	errMediaFileUnreadable = errors.New("media file cannot be read")
	errMediaStorageOffline = errors.New("the storage of the media file does not answer")
)

// Long enough for a disk that has to spin up
var openFileTimeout = 20 * time.Second

// Every path that opens a file goes through here, extras included, and a stamped missing file stays refused until a scan finds it
func (s *Server) getMediaFilePath(fileID uuid.UUID) (string, error) {
	full, missing, err := s.storedMediaFile(fileID)
	if err == nil && missing {
		return "", errMediaFileMissing
	}
	return full, err
}

func (s *Server) storedMediaFile(fileID uuid.UUID) (full string, missing bool, err error) {
	var relative string
	var since sql.NullTime
	err = s.db.QueryRow(`SELECT file_path, missing_since FROM playable_files WHERE id = $1`, fileID).Scan(&relative, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, errMediaFileMissing
	}
	if err != nil {
		return "", false, err
	}
	full, err = s.resolveMediaFile(relative)
	return full, since.Valid, err
}

func (s *Server) resolveMediaFile(relative string) (string, error) {
	if full := mediapath.Resolve(s.config.MediaPath, relative); remotemedia.Holds(full) {
		return full, nil
	}
	if filepath.IsAbs(relative) {
		return "", fmt.Errorf("media file path must be relative")
	}
	full := filepath.Clean(filepath.Join(s.config.MediaPath, relative))
	// Library roots may be siblings of the media root, stored as "../other/..", so both bases are accepted
	if !mediapath.Within(filepath.Clean(s.config.MediaPath), full) {
		if _, inLibrary := s.libraryOfPath(full); !inLibrary {
			return "", fmt.Errorf("media file path escapes allowed roots")
		}
	}
	return full, nil
}

// The path of a file a request is about to open, refused with the missing-file error when storage does not hold it
func (s *Server) openableMediaFile(ctx context.Context, fileID uuid.UUID) (string, error) {
	full, missing, err := s.storedMediaFile(fileID)
	if err != nil {
		return "", err
	}
	// Opened rather than only looked at, since a file the server may not read still answers to stat
	err = s.openWithin(ctx, full)
	if missing {
		// Files that are back have to pass a scan first, since something else may lie under the name by now
		if err == nil {
			s.rescanVanishedFile(fileID)
		}
		return "", errMediaFileMissing
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.rescanVanishedFile(fileID)
			return "", errMediaFileMissing
		}
		if errors.Is(err, errMediaStorageOffline) {
			logbuffer.Logf("warn", "stream", "The storage of %s did not answer within %s", full, openFileTimeout)
			return "", errMediaStorageOffline
		}
		logbuffer.Logf("warn", "stream", "Could not open %s: %v", full, err)
		return "", errMediaFileUnreadable
	}
	return full, nil
}

// Dead network mounts never return from open, so every request for the same file shares the one call that hangs
func (s *Server) openWithin(ctx context.Context, full string) error {
	if remotemedia.Holds(full) {
		return remotemedia.Check(ctx, full)
	}
	result := s.fileOpens.DoChan(full, func() (any, error) {
		return nil, checkMediaFile(context.Background(), full)
	})
	timer := time.NewTimer(openFileTimeout)
	defer timer.Stop()
	select {
	case opened := <-result:
		return opened.Err
	case <-timer.C:
		return errMediaStorageOffline
	case <-ctx.Done():
		return ctx.Err()
	}
}

var checkMediaFile = remotemedia.Check

// One scan of the folder per file and ten minutes is enough, since the scan stamps the file and later requests stop here
const vanishedRescanEvery = 10 * time.Minute

func (s *Server) rescanVanishedFile(fileID uuid.UUID) {
	if s.jobs == nil {
		return
	}
	now := time.Now()
	if last, ok := s.vanishedFiles.Load(fileID); ok && now.Sub(last.(time.Time)) < vanishedRescanEvery {
		return
	}
	s.vanishedFiles.Range(func(id, seen any) bool {
		if now.Sub(seen.(time.Time)) >= vanishedRescanEvery {
			s.vanishedFiles.Delete(id)
		}
		return true
	})
	s.vanishedFiles.Store(fileID, now)
	s.startBackground(func() {
		var libraryID uuid.UUID
		var relative string
		if err := s.db.QueryRowContext(s.bgCtx(), `
			SELECT m.library_id, mf.file_path FROM playable_files mf JOIN media m ON m.id = mf.media_id WHERE mf.id = $1
		`, fileID).Scan(&libraryID, &relative); err != nil {
			return
		}
		folder := s.titleFolder(libraryID, relative)
		if _, _, err := s.jobs.EnqueueScan(s.bgCtx(), libraryID, scanner.ScanRequest{Source: "changes", Paths: []string{folder}}); err != nil {
			s.logDebug("stream: could not queue a scan for the vanished file %s: %v", relative, err)
		}
	})
}

// Change detection names folders in the same way, so a request for either joins the one that waits. Files that lie in the library folder itself get that folder
func (s *Server) titleFolder(libraryID uuid.UUID, relative string) string {
	base := s.config.MediaPath
	folder := filepath.Dir(mediapath.Resolve(base, relative))
	root := ""
	for _, path := range s.fetchLibraryPaths(libraryID) {
		candidate := filepath.Clean(mediapath.Resolve(base, path.Path))
		if len(candidate) > len(root) && mediapath.Within(candidate, folder) {
			root = candidate
		}
	}
	if root == "" {
		return relative
	}
	for folder != root && filepath.Dir(folder) != root {
		folder = filepath.Dir(folder)
	}
	return mediapath.Relative(base, folder)
}

// Files that do not play answer with the catalog code, so every client can say why
func respondMediaFileError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errMediaFileMissing):
		jsonError(c, http.StatusNotFound, ErrFileMissing, "Media file not found on disk")
	case errors.Is(err, errMediaStorageOffline):
		c.Header("Retry-After", "5")
		jsonError(c, http.StatusServiceUnavailable, ErrStorageOffline, "The storage of the media file does not answer")
	case errors.Is(err, errMediaFileUnreadable):
		jsonError(c, http.StatusInternalServerError, ErrFileUnreadable, "Media file cannot be read")
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not open media file"})
	}
}

// Library paths are resolved the same way the scanner resolves them, and the deepest root wins when one library folder sits inside another
func (s *Server) libraryOfPath(full string) (uuid.UUID, bool) {
	rows, err := s.db.Query(`SELECT library_id, path FROM library_paths`)
	if err != nil {
		return uuid.Nil, false
	}
	defer rows.Close()
	mediaBase := filepath.Clean(s.config.MediaPath)
	best, bestLen := uuid.Nil, -1
	for rows.Next() {
		var libraryID uuid.UUID
		var p string
		if err := rows.Scan(&libraryID, &p); err != nil {
			s.logDebug("library roots: skipped a row that failed to scan: %v", err)
			continue
		}
		root := filepath.Clean(mediapath.Resolve(mediaBase, p))
		if len(root) > bestLen && mediapath.Within(root, full) {
			best, bestLen = libraryID, len(root)
		}
	}
	if rows.Err() != nil || bestLen < 0 {
		return uuid.Nil, false
	}
	return best, true
}

func (s *Server) serveFileRange(c *gin.Context, fullPath string) {
	file, err := remotemedia.Open(c.Request.Context(), fullPath)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	defer file.Close()

	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Type", contentTypeForPath(fullPath))
	// ServeContent answers single and multi-range requests, If-Range and 416 by itself
	http.ServeContent(c.Writer, c.Request, filepath.Base(fullPath), file.Modified, file)
}

func contentTypeForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".m4b", ".aac":
		return "audio/mp4"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".ts", ".m2ts", ".mts":
		return "video/mp2t"
	case ".avi":
		return "video/x-msvideo"
	case ".ogv":
		return "video/ogg"
	default:
		return "video/mp4"
	}
}
