// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for scheduled-job settings normalization

package api

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

func TestNormalizeJobsSettings(t *testing.T) {
	got := normalizeJobsSettings(models.JobsSettings{})
	if got.CastSyncIntervalHours != 6 || got.CertificationSyncIntervalHours != 6 {
		t.Errorf("zero sync intervals should default to 6, got %d/%d", got.CastSyncIntervalHours, got.CertificationSyncIntervalHours)
	}
	if got.TrickplayPregenIntervalHours != 24 || got.MaintenanceIntervalHours != 24 {
		t.Errorf("zero hour intervals should default to 24, got %d/%d", got.TrickplayPregenIntervalHours, got.MaintenanceIntervalHours)
	}
	if got.TrickplayPregenEnabled {
		t.Error("trickplay pregen must default to disabled")
	}
	if got.CastSyncMaxMembers != 15 || got.CastSyncRetryHours != 168 {
		t.Errorf("cast defaults should stay at 15 actors and a 7 day retry, got %d/%d", got.CastSyncMaxMembers, got.CastSyncRetryHours)
	}

	got = normalizeJobsSettings(models.JobsSettings{
		CastSyncIntervalHours:          1,
		CastSyncMaxMembers:             1000,
		CastSyncRetryHours:             1,
		CertificationSyncIntervalHours: 100000,
		TrickplayPregenIntervalHours:   100000,
		MaintenanceIntervalHours:       1,
	})
	if got.CastSyncMaxMembers != 100 {
		t.Errorf("cast member cap should clamp to 100, got %d", got.CastSyncMaxMembers)
	}
	if got.CastSyncRetryHours != 1 {
		t.Errorf("a one hour retry window should stay 1, got %d", got.CastSyncRetryHours)
	}
	if got.CastSyncIntervalHours != 1 {
		t.Errorf("cast interval 1 should stay 1, got %d", got.CastSyncIntervalHours)
	}
	if got.CertificationSyncIntervalHours != 720 {
		t.Errorf("certification interval should clamp to 720, got %d", got.CertificationSyncIntervalHours)
	}
	if got.TrickplayPregenIntervalHours != 720 {
		t.Errorf("pregen interval should clamp to 720, got %d", got.TrickplayPregenIntervalHours)
	}
	if got.MaintenanceIntervalHours != 1 {
		t.Errorf("maintenance interval 1 should stay 1, got %d", got.MaintenanceIntervalHours)
	}

	if settingsval.BoolDefault(got.CertificationSyncEnabled, true) != true || settingsval.BoolDefault(got.MaintenanceEnabled, true) != true {
		t.Error("nil enable flags should default to enabled")
	}
}

func TestPregenSettingsNormalize(t *testing.T) {
	defaults := normalizeJobsSettings(models.JobsSettings{})
	if defaults.TrickplayPregenWorkers != 1 || defaults.TrickplayPregenPriority != pregenPriorityLow {
		t.Errorf("defaults = %d files at %q, want one file at low priority", defaults.TrickplayPregenWorkers, defaults.TrickplayPregenPriority)
	}
	if !settingsval.BoolDefault(defaults.TrickplayPregenPauseForPlayback, true) {
		t.Error("an install that never saved the pause setting must hold for playback")
	}
	cases := []struct {
		name         string
		in           models.JobsSettings
		wantWorkers  int
		wantPriority string
	}{
		{"parallel files stop at the most the transcoder admits", models.JobsSettings{TrickplayPregenWorkers: 99}, transcode.MaxPregenWorkers, pregenPriorityLow},
		{"a negative count falls back to one file", models.JobsSettings{TrickplayPregenWorkers: -3}, 1, pregenPriorityLow},
		{"normal priority is kept", models.JobsSettings{TrickplayPregenWorkers: 2, TrickplayPregenPriority: pregenPriorityNormal}, 2, pregenPriorityNormal},
		{"an unknown priority runs low", models.JobsSettings{TrickplayPregenPriority: "realtime"}, 1, pregenPriorityLow},
	}
	for _, tc := range cases {
		got := normalizeJobsSettings(tc.in)
		if got.TrickplayPregenWorkers != tc.wantWorkers || got.TrickplayPregenPriority != tc.wantPriority {
			t.Errorf("%s: got %d files at %q", tc.name, got.TrickplayPregenWorkers, got.TrickplayPregenPriority)
		}
	}
}
