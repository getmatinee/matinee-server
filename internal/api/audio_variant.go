// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Reduced-bitrate audio renditions shared by streaming and offline downloads

package api

import (
	"context"
	"path/filepath"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type audioVariantMode int

const audioRenditionWait = 30 * time.Second

const (
	audioVariantOriginal audioVariantMode = iota
	audioVariantReady
	audioVariantProcessing
	audioVariantBackoff
	audioVariantUnavailable
	// Nothing rendered, nothing running. Only reported when kick is false
	audioVariantNone
)

type audioVariantState struct {
	mode       audioVariantMode
	path       string
	sizeBytes  int64
	retryAfter time.Duration
	duration   float64
}

// Kick renders a missing rendition in the background, required wants one even where it saves no bandwidth
func (s *Server) resolveAudioVariant(c *gin.Context, fileID uuid.UUID, filePath string, kbps int, info *transcode.MediaInfo, kick, required bool) audioVariantState {
	st := audioVariantState{mode: audioVariantOriginal}
	if kbps <= 0 || !transcode.AllowedAudioKbps[kbps] {
		return st
	}
	if info == nil {
		probeCtx, cancelProbe := context.WithTimeout(c.Request.Context(), 20*time.Second)
		info, _ = transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
		cancelProbe()
	}
	sourceBitrate := 0
	if info != nil {
		sourceBitrate = info.BitRate
		st.duration = info.Duration
	}
	if !required && !shouldTranscodeAudio(sourceBitrate, kbps, filepath.Ext(filePath)) {
		return st
	}
	if path, size, ready := transcode.AudioRenditionReady(s.downloadBaseDir(), fileID.String(), filePath, kbps); ready {
		st.mode = audioVariantReady
		st.path = path
		st.sizeBytes = size
		return st
	}
	if transcode.AudioRenditionInProgress(fileID.String(), kbps) {
		st.mode = audioVariantProcessing
		return st
	}
	if retryAfter := transcode.AudioRenditionRetryAfter(s.downloadBaseDir(), fileID.String(), kbps); retryAfter > 0 {
		st.mode = audioVariantBackoff
		st.retryAfter = retryAfter
		return st
	}
	if kick {
		userID, _ := s.currentUserID(c)
		if err := transcode.EnsureAudioRendition(s.bgCtx(), transcode.FFmpegBin, s.downloadBaseDir(), userID.String(), fileID.String(), filePath, kbps, s.downloadCacheMaxBytes()); err != nil {
			st.mode = audioVariantUnavailable
			return st
		}
		st.mode = audioVariantProcessing
		return st
	}
	st.mode = audioVariantNone
	return st
}

// Tracks render in a few seconds, so a short wait beats a playback error for a client that cannot decode the original
func (s *Server) awaitAudioRendition(ctx context.Context, fileID uuid.UUID, filePath string, kbps int) bool {
	ctx, cancel := context.WithTimeout(ctx, audioRenditionWait)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, _, ready := transcode.AudioRenditionReady(s.downloadBaseDir(), fileID.String(), filePath, kbps); ready {
			return true
		}
		if !transcode.AudioRenditionInProgress(fileID.String(), kbps) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}
