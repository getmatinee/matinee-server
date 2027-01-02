// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Analysis failures must leave episodes eligible for another detection pass

package introdetect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAnalysisCommandFailuresRemainRetryable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nprintf '{\"chapters\":[],\"streams\":[{\"codec_type\":\"audio\"}]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, 2} {
		for _, brokenProbe := range []bool{false, true} {
			cfg := DefaultConfig()
			cfg.FFmpegBin = filepath.Join(dir, "missing-ffmpeg")
			cfg.FFprobeBin = probe
			if brokenProbe {
				cfg.FFprobeBin = filepath.Join(dir, "missing-probe")
			}
			eps := make([]Episode, count)
			for i := range eps {
				eps[i] = Episode{MediaFileID: uuid.New(), Path: "episode.mkv", Duration: 1200}
			}
			results, err := AnalyzeSeason(context.Background(), cfg, eps)
			if err == nil {
				t.Errorf("%d episodes, broken probe=%v: command failure marked conclusive", count, brokenProbe)
			}
			if len(results) != count {
				t.Errorf("lost partial result identities: %+v", results)
			}
		}
	}
}

func TestConsensusSnippetFailureLeavesTheReferenceEpisodeIntact(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FFmpegBin = filepath.Join(t.TempDir(), "missing-ffmpeg")
	eps := []Episode{
		{MediaFileID: uuid.New(), Path: "reference.mkv", Duration: 1200},
		{MediaFileID: uuid.New(), Path: "straggler.mkv", Duration: 1200},
	}
	results := []Result{
		{MediaFileID: eps[0].MediaFileID, Intro: &Segment{Start: 0, End: 60, Source: "fingerprint"}},
		{MediaFileID: eps[1].MediaFileID},
	}
	failed := map[int]error{}

	if err := consensusIntroPass(context.Background(), cfg, eps, results, map[int][]uint32{}, []bool{true, true}, failed); err != nil {
		t.Fatalf("the pass returned %v, want a live context to keep the season going", err)
	}
	if len(failed) != 0 {
		t.Errorf("a snippet failure recorded %v, want no episode marked as failed", failed)
	}
	if results[0].Intro == nil {
		t.Error("the reference episode lost the intro it had already found")
	}
}

func TestAudioLessEpisodeDoesNotBlockHealthyEpisodes(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	script := `#!/bin/sh
for arg do path="$arg"; done
case "$path" in
  *silent*) printf '%s' '{"chapters":[],"streams":[{"codec_type":"video"}]}' ;;
  *broken*) exit 1 ;;
  *) printf '%s' '{"chapters":[{"start_time":"0","end_time":"60","tags":{"title":"Intro"}},{"start_time":"1100","end_time":"1200","tags":{"title":"Credits"}}],"streams":[{"codec_type":"audio"}]}' ;;
esac
`
	if err := os.WriteFile(probe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.FFprobeBin = probe
	cfg.FFmpegBin = filepath.Join(dir, "must-not-run")
	eps := []Episode{{MediaFileID: uuid.New(), Path: "silent", Duration: 1200}, {MediaFileID: uuid.New(), Path: "healthy", Duration: 1200}}
	results, err := AnalyzeSeason(context.Background(), cfg, eps)
	if err != nil || !results[0].Complete || results[0].Skipped == "" || results[1].Intro == nil || !results[1].Complete {
		t.Fatalf("silent episode blocked analysis: %+v, %v", results, err)
	}
	eps[0].Path = "broken"
	results, err = AnalyzeSeason(context.Background(), cfg, eps)
	if err == nil || results[0].Complete || results[0].Failure == "" || !results[1].Complete || results[1].Intro == nil {
		t.Fatalf("failed episode lost healthy results or retry eligibility: %+v, %v", results, err)
	}
}

func TestAStalledFileIsRecordedWhileTheSeasonGoesOn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	probe, ffmpeg := filepath.Join(dir, "probe"), filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nprintf '{\"chapters\":[],\"streams\":[{\"codec_type\":\"audio\"}]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\ncase \"$*\" in *stalled*) exec sleep 60 ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := fileTimeout
	fileTimeout = 2 * time.Second
	t.Cleanup(func() { fileTimeout = previous })
	cfg := DefaultConfig()
	cfg.FFmpegBin, cfg.FFprobeBin = ffmpeg, probe
	eps := []Episode{{MediaFileID: uuid.New(), Path: "stalled.mkv", Duration: 1200}, {MediaFileID: uuid.New(), Path: "healthy.mkv", Duration: 1200}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	results, err := AnalyzeSeason(ctx, cfg, eps)
	if ctx.Err() != nil {
		t.Fatal("the stalled file used up the time of the season")
	}
	if err == nil || results[0].Complete || results[0].Failure == "" {
		t.Errorf("stalled file = %+v, error %v, want a recorded failure", results[0], err)
	}
	if !results[1].Complete {
		t.Errorf("the healthy episode was left open: %+v", results[1])
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Error("the failure reads as an expired season, which stops the sweep")
	}
}
