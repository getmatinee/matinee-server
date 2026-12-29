// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Reduced-bitrate aac renditions for music streaming and offline downloads, built on the render machinery of download.go

package transcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

// Anything else is rejected at the API layer so cache keys stay bounded
var AllowedAudioKbps = map[int]bool{128: true, 192: true, 320: true}

func audioRenditionKey(fileID string, kbps int) string {
	return fmt.Sprintf("%s-a%d", fileID, kbps)
}

func audioRenditionPath(baseDir, fileID string, kbps int) string {
	return filepath.Join(DownloadDir(baseDir), audioRenditionKey(fileID, kbps)+".m4a")
}

func AudioRenditionReady(baseDir, fileID, inputPath string, kbps int) (string, int64, bool) {
	return renderReadyAt(audioRenditionPath(baseDir, fileID, kbps), inputPath)
}

func AudioRenditionInProgress(fileID string, kbps int) bool {
	return renderInProgressForKey(audioRenditionKey(fileID, kbps))
}

// 0 means a new attempt is allowed
func AudioRenditionRetryAfter(baseDir, fileID string, kbps int) time.Duration {
	return renderRetryAfterForKey(baseDir, audioRenditionKey(fileID, kbps))
}

func AudioRenditionProgress(baseDir, fileID string, kbps int, durationSeconds float64) DownloadProgressInfo {
	return downloadProgressForKey(baseDir, audioRenditionKey(fileID, kbps), durationSeconds)
}

func CancelAudioRender(fileID string, kbps int) bool {
	return cancelRenderForKey(audioRenditionKey(fileID, kbps))
}

func EnsureAudioRendition(ctx context.Context, ffmpegPath, baseDir, userID, fileID, inputPath string, kbps int, maxCacheBytes int64) error {
	if fileID == "" || inputPath == "" || baseDir == "" || !AllowedAudioKbps[kbps] {
		return nil
	}
	if AudioRenditionRetryAfter(baseDir, fileID, kbps) > 0 {
		return nil
	}
	key := audioRenditionKey(fileID, kbps)
	return startRender(renderSpec{
		ctx:           ctx,
		key:           key,
		userID:        userID,
		baseDir:       baseDir,
		label:         "Audio",
		timeout:       30 * time.Minute,
		maxCacheBytes: maxCacheBytes,
		limiter:       downloads.audioLimit,
		ready: func() bool {
			_, _, ok := AudioRenditionReady(baseDir, fileID, inputPath, kbps)
			return ok
		},
		artifactPath: func() string { return audioRenditionPath(baseDir, fileID, kbps) },
		generate: func(renderCtx context.Context) error {
			return generateAudioRendition(renderCtx, ffmpegPath, baseDir, key, inputPath, kbps)
		},
	})
}

func generateAudioRendition(ctx context.Context, ffmpegPath, baseDir, key, inputPath string, kbps int) error {
	ffmpegPath = ffmpegBin(ffmpegPath)
	dir := DownloadDir(baseDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	final := filepath.Join(dir, key+".m4a")
	part := final + ".part"
	progressPath := filepath.Join(dir, key+".progress")

	stamp, err := renderSource(inputPath)
	if err != nil {
		return err
	}
	started := time.Now()
	args := ffmpegrun.BatchArgs(
		"-y",
		"-i", inputPath,
		"-vn", "-map", "0:a:0",
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", kbps),
		"-movflags", "+faststart",
		"-progress", progressPath,
		"-f", "mp4",
		part,
	)
	if err := ffmpegrun.Run(ctx, ffmpegPath, args, ffmpegrun.Download); err != nil {
		return err
	}
	if err := publishRender(final, inputPath, stamp); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, key+".failed"))
	logbuffer.Logf("info", "downloads", "Audio render done key=%s wall=%s", key, time.Since(started).Round(time.Second))
	return nil
}
