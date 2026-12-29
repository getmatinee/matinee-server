// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for chapter title classification and positional gates

package introdetect

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/transcode"
)

func TestClassifyChapters(t *testing.T) {
	cfg := DefaultConfig()
	duration := 2400.0

	cases := []struct {
		name      string
		chapters  []transcode.ProbeChapter
		wantRecap bool
		wantIntro bool
		wantOutro bool
	}{
		{
			name: "recap chapter recognized at episode start",
			chapters: []transcode.ProbeChapter{
				{StartTime: "0", EndTime: "42", Tags: map[string]string{"title": "Previously On"}},
				{StartTime: "42", EndTime: "120", Tags: map[string]string{"title": "Opening"}},
			},
			wantRecap: true,
			wantIntro: true,
		},
		{
			name: "german recap and abspann recognized",
			chapters: []transcode.ProbeChapter{
				{StartTime: "0", EndTime: "35", Tags: map[string]string{"title": "Was bisher geschah"}},
				{StartTime: "35", EndTime: "110", Tags: map[string]string{"title": "Vorspann"}},
				{StartTime: "2250", EndTime: "2400", Tags: map[string]string{"title": "Abspann"}},
			},
			wantRecap: true,
			wantIntro: true,
			wantOutro: true,
		},
		{
			name: "recap-titled chapter mid-episode rejected",
			chapters: []transcode.ProbeChapter{
				{StartTime: "600", EndTime: "660", Tags: map[string]string{"title": "Recap"}},
			},
		},
		{
			name: "intro and credits recognized",
			chapters: []transcode.ProbeChapter{
				{StartTime: "0", EndTime: "85", Tags: map[string]string{"title": "Intro"}},
				{StartTime: "2200", EndTime: "2400", Tags: map[string]string{"title": "End Credits"}},
			},
			wantIntro: true,
			wantOutro: true,
		},
		{
			name: "anime OP and preview",
			chapters: []transcode.ProbeChapter{
				{StartTime: "90", EndTime: "180", Tags: map[string]string{"title": "OP"}},
				{StartTime: "2300", EndTime: "2390", Tags: map[string]string{"title": "Next Episode Preview"}},
			},
			wantIntro: true,
			wantOutro: true,
		},
		{
			name: "generic titles skipped",
			chapters: []transcode.ProbeChapter{
				{StartTime: "0", EndTime: "300", Tags: map[string]string{"title": "Chapter 01"}},
				{StartTime: "300", EndTime: "600", Tags: map[string]string{"title": "Scene 3"}},
			},
		},
		{
			name: "mislabeled credits mid-episode rejected",
			chapters: []transcode.ProbeChapter{
				{StartTime: "960", EndTime: "1100", Tags: map[string]string{"title": "Credits"}},
			},
		},
		{
			name: "intro chapter too late rejected",
			chapters: []transcode.ProbeChapter{
				{StartTime: "900", EndTime: "990", Tags: map[string]string{"title": "Opening"}},
			},
		},
		{
			name: "main title recognized",
			chapters: []transcode.ProbeChapter{
				{StartTime: "45", EndTime: "120", Tags: map[string]string{"title": "Main Titles"}},
			},
			wantIntro: true,
		},
	}

	for _, c := range cases {
		recap, intro, outro := classifyChapters(transcode.ParseChapters(c.chapters), duration, cfg)
		if (recap != nil) != c.wantRecap {
			t.Errorf("%s: recap = %v, want present=%v", c.name, recap, c.wantRecap)
		}
		if (intro != nil) != c.wantIntro {
			t.Errorf("%s: intro = %v, want present=%v", c.name, intro, c.wantIntro)
		}
		if (outro != nil) != c.wantOutro {
			t.Errorf("%s: outro = %v, want present=%v", c.name, outro, c.wantOutro)
		}
		if intro != nil && intro.Source != "chapter" {
			t.Errorf("%s: intro source = %q", c.name, intro.Source)
		}
	}
}
