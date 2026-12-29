// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Single-frame renders, embedded cover art, the blurred backdrop from a square cover, scaled poster thumbnails and the stills of extras

package transcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// Written to a temp file first, since ffmpeg may be killed halfway. inputArgs go before -i, where a seek is cheap
func renderStill(ctx context.Context, ffmpegPath, src, dest string, inputArgs, videoArgs []string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp%s", dest, os.Getpid(), filepath.Ext(dest))
	args := ffmpegrun.BatchArgs("-y")
	args = append(args, inputArgs...)
	args = append(args,
		"-i", src,
		"-map", "0:v:0",
		"-frames:v", "1",
	)
	args = append(args, videoArgs...)
	args = append(args, tmp)
	if err := ffmpegrun.Run(ctx, ffmpegBin(ffmpegPath), args, ffmpegrun.Playback); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

func RenderSquareIcon(ctx context.Context, ffmpegPath, src, dest string, size int) error {
	filter := fmt.Sprintf(
		"scale=w=%d:h=%d:force_original_aspect_ratio=decrease,format=rgba,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black@0",
		size, size, size, size)
	return renderStill(ctx, ffmpegPath, src, dest, nil, []string{"-vf", filter, "-c:v", "png"})
}

func ExtractAttachedPicture(ctx context.Context, ffmpegPath, src, dest string) error {
	return renderStill(ctx, ffmpegPath, src, dest, nil, []string{"-c", "copy"})
}

// Fallback for audiobook catalogs that only publish square covers
func RenderCoverBackdrop(ctx context.Context, ffmpegPath, coverPath, dest string) error {
	return renderStill(ctx, ffmpegPath, coverPath, dest, nil, []string{
		"-vf", "scale=1920:1080:force_original_aspect_ratio=increase,crop=1920:1080,boxblur=24:2",
		"-q:v", "4",
	})
}

func RenderThumbnail(ctx context.Context, ffmpegPath, src, dest string, width int) error {
	args := []string{"-vf", fmt.Sprintf("scale=%d:-2", width)}
	if strings.EqualFold(filepath.Ext(dest), ".png") {
		args = append(args, "-c:v", "png")
	} else {
		args = append(args, "-c:v", "mjpeg", "-q:v", "3")
	}
	return renderStill(ctx, ffmpegPath, src, dest, nil, args)
}

// Width of an extra's still, twice the 260 px card the web draws, and /api/extras/:id/still?w= scales it down further
const extraStillWidth = 640

// One quarter into the file passes the black frames and studio logos most videos open with, and a file of unknown length uses its first frame
func ExtraStillOffset(durationSeconds float64) float64 {
	if durationSeconds <= 0 {
		return 0
	}
	return durationSeconds / 4
}

func RenderExtraStill(ctx context.Context, ffmpegPath, src, dest string, durationSeconds float64) error {
	return renderStill(ctx, ffmpegPath, src, dest,
		[]string{"-ss", strconv.FormatFloat(ExtraStillOffset(durationSeconds), 'f', 3, 64)},
		[]string{"-vf", fmt.Sprintf("scale=%d:-2", extraStillWidth), "-c:v", "mjpeg", "-q:v", "4"})
}

// Kept apart from the artwork /api/assets serves, because a still is only shown to those who may play its extra
func ExtraStillDir(metadataCachePath string) string {
	return filepath.Join(metadataCachePath, "extras")
}

func ExtraStillPath(metadataCachePath, extraID string) string {
	return filepath.Join(ExtraStillDir(metadataCachePath), extraID+".jpg")
}

// Removes the stills of extras that known does not report, which is how a deleted title takes its extras' pictures along, and answers the ids it removed
func CleanupExtraStills(metadataCachePath string, known func(extraID string) bool) []string {
	entries, err := os.ReadDir(ExtraStillDir(metadataCachePath))
	if err != nil {
		return nil
	}
	var removed []string
	for _, entry := range entries {
		name := entry.Name()
		id, isStill := strings.CutSuffix(name, ".jpg")
		if entry.IsDir() || !isStill || strings.Contains(id, ".") || known(id) {
			continue
		}
		if os.Remove(filepath.Join(ExtraStillDir(metadataCachePath), name)) == nil {
			removed = append(removed, id)
		}
	}
	return removed
}
