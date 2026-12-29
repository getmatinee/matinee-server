// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Overload leaves media analysis and subtitles retryable without content failure markers

package ffmpegrun_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/introdetect"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func saturate(t *testing.T, class ffmpegrun.WorkClass) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	for range 64 {
		workers.Go(func() {
			for ctx.Err() == nil {
				err := ffmpegrun.Run(ctx, "/bin/sleep", []string{"30"}, class)
				if !errors.Is(err, ffmpegrun.ErrBusy) {
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	t.Cleanup(func() { cancel(); workers.Wait() })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		probe, stop := context.WithTimeout(ctx, 10*time.Millisecond)
		err := ffmpegrun.Run(probe, "/bin/true", nil, class)
		stop()
		if errors.Is(err, ffmpegrun.ErrBusy) {
			return
		}
	}
	t.Fatal("helper admission did not saturate")
}

func TestBusyHelpersDoNotRecordContentFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process fixtures")
	}
	manager := transcode.NewManager(transcode.ManagerConfig{FFmpegPath: "/bin/true", CacheDir: t.TempDir(), MaxConcurrentJobs: 1})
	defer manager.Shutdown(context.Background())
	defer ffmpegrun.ConfigureLimits(3)
	t.Run("subtitles", func(t *testing.T) {
		saturate(t, ffmpegrun.Playback)
		for range 2 {
			_, err := manager.ExtractSubtitleVTT(context.Background(), "film.mkv", transcode.SubtitleRendition{})
			var failure *transcode.SubtitleFailure
			if !errors.Is(err, ffmpegrun.ErrBusy) || !errors.As(err, &failure) || failure.RetryAfter != 0 {
				t.Fatalf("admission pressure changed subtitle retry state: %v", err)
			}
		}
	})
	t.Run("previews", func(t *testing.T) {
		saturate(t, ffmpegrun.Preview)
		base := t.TempDir()
		input := filepath.Join(base, "film.mkv")
		if err := os.WriteFile(input, []byte("media"), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			_, err := transcode.GenerateTrickplaySync(context.Background(), "/bin/true", base, "file", input, 120, transcode.TrickplayInterval, ffmpegrun.Preview, nil, nil)
			if !errors.Is(err, ffmpegrun.ErrBusy) {
				t.Fatalf("trickplay backoff hid admission: %v", err)
			}
		}
	})
	t.Run("analysis", func(t *testing.T) {
		saturate(t, ffmpegrun.Analysis)
		cfg := introdetect.DefaultConfig()
		cfg.FFprobeBin = "/bin/true"
		eps := []introdetect.Episode{{MediaFileID: uuid.New(), Path: "episode.mkv", Duration: 1200}}
		results, err := introdetect.AnalyzeSeason(context.Background(), cfg, eps)
		if !errors.Is(err, ffmpegrun.ErrBusy) || len(results) != 1 || results[0].Complete || results[0].Failure != "" {
			t.Fatalf("admission pressure became episode failure: %+v, %v", results, err)
		}
	})
}
