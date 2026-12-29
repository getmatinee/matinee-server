// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// WebVTT files of offline downloads, extracted once in the background and kept in the download cache

package transcode

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

// Embedded tracks demux the whole source, so a large file on slow storage needs minutes
const downloadSubtitleTimeout = 30 * time.Minute

// Named after the track's source and stream rather than its list position, which a new sidecar file shifts
func downloadSubtitleKey(fileID string, sub SubtitleRendition) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", sub.SourcePath, sub.StreamIndex))
	return fileID + "-sub-" + hex.EncodeToString(sum[:8])
}

func downloadSubtitlePath(baseDir, fileID string, sub SubtitleRendition) string {
	return filepath.Join(DownloadDir(baseDir), downloadSubtitleKey(fileID, sub)+".vtt")
}

func DownloadSubtitleReady(baseDir, fileID, videoPath string, sub SubtitleRendition) (string, bool) {
	path, _, ok := renderReadyAt(downloadSubtitlePath(baseDir, fileID, sub), cmp.Or(sub.SourcePath, videoPath))
	return path, ok
}

func DownloadSubtitleInProgress(fileID string, sub SubtitleRendition) bool {
	return renderInProgressForKey(downloadSubtitleKey(fileID, sub))
}

// 0 means a new attempt is allowed
func DownloadSubtitleRetryAfter(baseDir, fileID string, sub SubtitleRendition) time.Duration {
	return renderRetryAfterForKey(baseDir, downloadSubtitleKey(fileID, sub))
}

func EnsureDownloadSubtitle(ctx context.Context, ffmpegPath, baseDir, userID, fileID, videoPath string, sub SubtitleRendition, maxCacheBytes int64) error {
	if fileID == "" || videoPath == "" || baseDir == "" || sub.BurnIn {
		return nil
	}
	if DownloadSubtitleRetryAfter(baseDir, fileID, sub) > 0 {
		return nil
	}
	key := downloadSubtitleKey(fileID, sub)
	return startRender(renderSpec{
		ctx:           ctx,
		key:           key,
		userID:        userID,
		baseDir:       baseDir,
		label:         "Subtitle",
		timeout:       downloadSubtitleTimeout,
		maxCacheBytes: maxCacheBytes,
		limiter:       downloads.subtitleLimit,
		ready: func() bool {
			_, ok := DownloadSubtitleReady(baseDir, fileID, videoPath, sub)
			return ok
		},
		artifactPath: func() string { return downloadSubtitlePath(baseDir, fileID, sub) },
		generate: func(renderCtx context.Context) error {
			return generateDownloadSubtitle(renderCtx, ffmpegPath, baseDir, key, videoPath, sub)
		},
	})
}

func generateDownloadSubtitle(ctx context.Context, ffmpegPath, baseDir, key, videoPath string, sub SubtitleRendition) error {
	dir := DownloadDir(baseDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	final := filepath.Join(dir, key+".vtt")
	part := final + ".part"
	source := cmp.Or(sub.SourcePath, videoPath)
	stamp, err := renderSource(source)
	if err != nil {
		return err
	}
	started := time.Now()
	if err := ffmpegrun.Run(ctx, ffmpegBin(ffmpegPath), subtitleVTTArgs(videoPath, sub, part), ffmpegrun.Download); err != nil {
		return err
	}
	if err := publishRender(final, source, stamp); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, key+".failed"))
	logbuffer.Logf("info", "downloads", "Subtitle render done key=%s wall=%s", key, time.Since(started).Round(time.Second))
	return nil
}
