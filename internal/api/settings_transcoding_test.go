// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the transcoding settings bounds

package api

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestNormalizeTranscodingSettingsBounds(t *testing.T) {
	cases := []struct {
		name string
		in   models.TranscodingSettings
		want models.TranscodingSettings
	}{
		{"negative bitrate cap means unlimited", models.TranscodingSettings{MaxRemoteBitrateKbps: -5}, models.TranscodingSettings{MaxRemoteBitrateKbps: 0}},
		{"segment length has a ceiling", models.TranscodingSettings{SegmentDuration: 10000}, models.TranscodingSettings{SegmentDuration: maxSegmentDuration}},
		{"segment length has a floor", models.TranscodingSettings{SegmentDuration: 0.5}, models.TranscodingSettings{SegmentDuration: minSegmentDuration}},
		{"height stops at 8K", models.TranscodingSettings{MaxRemoteHeight: 99999}, models.TranscodingSettings{MaxRemoteHeight: maxRemoteHeight}},
	}
	for _, tc := range cases {
		got := normalizeTranscodingSettings(tc.in)
		switch {
		case tc.want.MaxRemoteBitrateKbps != got.MaxRemoteBitrateKbps && tc.in.MaxRemoteBitrateKbps != 0:
			t.Errorf("%s: bitrate = %d", tc.name, got.MaxRemoteBitrateKbps)
		case tc.in.SegmentDuration != 0 && got.SegmentDuration != tc.want.SegmentDuration:
			t.Errorf("%s: segment = %v", tc.name, got.SegmentDuration)
		case tc.in.MaxRemoteHeight != 0 && got.MaxRemoteHeight != tc.want.MaxRemoteHeight:
			t.Errorf("%s: height = %d", tc.name, got.MaxRemoteHeight)
		}
	}
	def := normalizeTranscodingSettings(models.TranscodingSettings{})
	if def.SegmentDuration != 4 || def.MaxRemoteHeight != 1080 || def.HWAccelOverride != "auto" {
		t.Fatalf("defaults = %+v", def)
	}
}

// The bitrate cap bounds the ladder on its own, and refusing direct play also needs a cap to measure against
func TestDirectPlayBitrateCapIsOptIn(t *testing.T) {
	if defaultTranscodingSettings().DirectPlayBitrateCap {
		t.Error("the shipped default must not refuse direct play")
	}
	kept := normalizeTranscodingSettings(models.TranscodingSettings{MaxRemoteBitrateKbps: 6000, DirectPlayBitrateCap: true})
	if !kept.DirectPlayBitrateCap {
		t.Error("an admin opting in with a cap set must keep the choice")
	}
	off := normalizeTranscodingSettings(models.TranscodingSettings{MaxRemoteBitrateKbps: 6000})
	if off.DirectPlayBitrateCap {
		t.Error("a payload without the flag must stay opted out")
	}
	uncapped := normalizeTranscodingSettings(models.TranscodingSettings{MaxRemoteBitrateKbps: 0, DirectPlayBitrateCap: true})
	if uncapped.DirectPlayBitrateCap {
		t.Error("without a bitrate cap there is nothing to refuse direct play against")
	}
}

// Decoding reads keyframes only, so a denser interval costs only storage. Unoffered values fall back to the default
func TestPreviewIntervalIsOneOfTheOfferedOnes(t *testing.T) {
	for interval, want := range map[int]int{0: 10, -1: 10, 1: 10, 2: 10, 5: 5, 10: 10, 11: 10, 999: 10} {
		if got := normalizeTranscodingSettings(models.TranscodingSettings{TrickplayInterval: interval}).TrickplayInterval; got != want {
			t.Errorf("interval %d normalized to %d, want %d", interval, got, want)
		}
	}
	if got := defaultTranscodingSettings().TrickplayInterval; got != 10 {
		t.Errorf("default interval = %d, want 10", got)
	}
}

// SEGMENT_DURATION seeds the stored value once, inside the same bounds the settings tab enforces
func TestSegmentDurationSeedIsBounded(t *testing.T) {
	cases := []struct {
		name string
		env  float64
		want float64
	}{
		{"an unset variable keeps the default", 0, 4},
		{"a value inside the range is seeded as is", 6, 6},
		{"a value above the ceiling is capped", 30, maxSegmentDuration},
		{"a value below the floor is raised", 1, minSegmentDuration},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			_, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'transcoding'`)
			t.Cleanup(func() {
				_, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'transcoding'`)
				f.server.transcodingSettings = settingCache[models.TranscodingSettings]{}
			})
			f.server.config.SegmentDuration = tc.env
			f.server.loadTranscodingSettings()
			stored, err := loadAppSetting(f.db, "transcoding", models.TranscodingSettings{})
			if err != nil || stored.SegmentDuration != tc.want {
				t.Errorf("stored segment duration = %v (%v), want %v", stored.SegmentDuration, err, tc.want)
			}
			f.server.transcodingSettings = settingCache[models.TranscodingSettings]{}
			if got := f.server.currentTranscodingSettings().SegmentDuration; got != tc.want {
				t.Errorf("seeded segment duration = %v, want %v", got, tc.want)
			}
		})
	}
}
