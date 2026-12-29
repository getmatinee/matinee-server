// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Recaps come from recap-titled chapters only, never from where an intro starts

package introdetect

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
)

func TestRecapOnlyFromRecapChapter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	script := `#!/bin/sh
for arg do path="$arg"; done
case "$path" in
  *coldopen*) printf '%s' '{"chapters":[{"start_time":"0","end_time":"95","tags":{"title":"Teaser"}},{"start_time":"95","end_time":"150","tags":{"title":"Intro"}},{"start_time":"1100","end_time":"1200","tags":{"title":"Credits"}}],"streams":[{"codec_type":"audio"}]}' ;;
  *) printf '%s' '{"chapters":[{"start_time":"0","end_time":"40","tags":{"title":"Previously on"}},{"start_time":"40","end_time":"95","tags":{"title":"Intro"}},{"start_time":"1100","end_time":"1200","tags":{"title":"Credits"}}],"streams":[{"codec_type":"audio"}]}' ;;
esac
`
	if err := os.WriteFile(probe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.FFprobeBin = probe
	cfg.FFmpegBin = filepath.Join(dir, "must-not-run")
	eps := []Episode{{MediaFileID: uuid.New(), Path: "coldopen", Duration: 1200}, {MediaFileID: uuid.New(), Path: "recap", Duration: 1200}}
	results, err := AnalyzeSeason(context.Background(), cfg, eps)
	if err != nil {
		t.Fatalf("analyse: %v", err)
	}
	if results[0].Intro == nil || results[0].Intro.Start != 95 {
		t.Fatalf("cold open episode intro = %+v, want the chapter at 95", results[0].Intro)
	}
	if results[0].Recap != nil {
		t.Errorf("late intro produced recap %+v, want none for a cold open", results[0].Recap)
	}
	if r := results[1].Recap; r == nil || r.Start != 0 || r.End != 40 || r.Source != "chapter" {
		t.Errorf("recap chapter episode recap = %+v, want the chapter 0 to 40", r)
	}
}
