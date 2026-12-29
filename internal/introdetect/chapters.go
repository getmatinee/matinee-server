// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Chapter-marker detection, the most reliable source and checked before any audio analysis

package introdetect

import (
	"context"
	"encoding/json"
	"regexp"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

var introTitleRe = regexp.MustCompile(`(?i)\b(intro(duction)?|opening|op|prologue theme|main title[s]?|title sequence|theme|vorspann|titelsequenz|generique|générique( de debut| de début)?|sigla( iniziale)?|cabecera)\b`)
var outroTitleRe = regexp.MustCompile(`(?i)\b(outro|ending|ed|end credits?|credits?|next episode|preview|abspann|vorschau|generique de fin|générique de fin|sigla finale|creditos|créditos)\b`)
var recapTitleRe = regexp.MustCompile(`(?i)\b(recap|previously|was bisher geschah|rueckblick|rückblick|zusammenfassung|precedemment|précédemment|riassunto|anteriormente)\b`)

const recapMaxStartSec = 10

// Generic titles like "Chapter 3" never match, because a wrong skip target is worse than none
func chapterSegments(ctx context.Context, cfg Config, path string, duration float64) (recap, intro, outro *Segment, hasAudio bool, err error) {
	out, err := ffmpegrun.Output(ctx, cfg.FFprobeBin, []string{
		"-v", "error", "-print_format", "json", "-show_chapters", "-show_entries", "stream=codec_type:chapter", path,
	}, ffmpegrun.Analysis)
	if err != nil {
		return nil, nil, nil, false, err
	}
	var parsed struct {
		Chapters []transcode.ProbeChapter `json:"chapters"`
		Streams  []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, nil, nil, false, err
	}
	recap, intro, outro = classifyChapters(transcode.ParseChapters(parsed.Chapters), duration, cfg)
	for _, stream := range parsed.Streams {
		if stream.CodecType == "audio" {
			hasAudio = true
		}
	}
	return recap, intro, outro, hasAudio, nil
}

// Recaps must start at the beginning, intros within the intro window, and outros within the outro window or the last fifth, whichever is larger
func classifyChapters(chapters []transcode.Chapter, duration float64, cfg Config) (recap, intro, outro *Segment) {
	outroEarliest := duration - cfg.OutroWindowSec
	if duration > 0 && duration*0.8 < outroEarliest {
		outroEarliest = duration * 0.8
	}
	for _, ch := range chapters {
		title, start, end := ch.Title, ch.Start, ch.End
		if title == "" {
			continue
		}
		if recap == nil && recapTitleRe.MatchString(title) && start < recapMaxStartSec {
			recap = &Segment{Start: start, End: end, Source: "chapter"}
			continue
		}
		if intro == nil && introTitleRe.MatchString(title) && start < cfg.IntroWindowSec {
			intro = &Segment{Start: start, End: end, Source: "chapter"}
			continue
		}
		if outro == nil && outroTitleRe.MatchString(title) && (duration <= 0 || start >= outroEarliest) {
			outro = &Segment{Start: start, End: end, Source: "chapter"}
		}
	}
	return recap, intro, outro
}
