// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the audio and subtitle track a title opens with

package api

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

//go:fix inline

func audioTracks(langs ...string) []models.MediaAudioTrack {
	out := make([]models.MediaAudioTrack, 0, len(langs))
	for i, lang := range langs {
		out = append(out, models.MediaAudioTrack{Language: new(lang), Default: i == 0})
	}
	return out
}

func subtitleTracks(langs ...string) []models.MediaSubtitleTrack {
	out := make([]models.MediaSubtitleTrack, 0, len(langs))
	for _, lang := range langs {
		out = append(out, models.MediaSubtitleTrack{Language: new(lang), Playable: true})
	}
	return out
}

func TestResolveAudio(t *testing.T) {
	tracks := audioTracks("ger", "eng", "jpn")
	cases := []struct {
		name   string
		prefs  effectivePreferences
		memory *seriesTrackMemory
		orig   string
		want   string
	}{
		{"no preference takes the container default", effectivePreferences{}, nil, "", "ger"},
		{"a preference the file carries wins", effectivePreferences{AudioLanguage: "eng"}, nil, "", "eng"},
		{"either ISO spelling of the preference matches", effectivePreferences{AudioLanguage: "deu"}, nil, "", "ger"},
		{"a preference the file lacks falls back", effectivePreferences{AudioLanguage: "swe"}, nil, "", "ger"},
		// Switching to English on one episode has to hold for the next
		{"the series memory outranks the preference", effectivePreferences{AudioLanguage: "ger"}, &seriesTrackMemory{AudioLanguage: "jpn"}, "", "jpn"},
		// An episode that dropped the track must not leave the viewer silent
		{"a remembered language the episode lacks falls back", effectivePreferences{}, &seriesTrackMemory{AudioLanguage: "swe"}, "", "ger"},
		{"original resolves against the title", effectivePreferences{AudioLanguage: originalAudioPreference}, nil, "jpn", "jpn"},
		{"original on an unrefreshed title falls through", effectivePreferences{AudioLanguage: originalAudioPreference}, nil, "", "ger"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveAudio(c.prefs, c.memory, tracks, c.orig); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	if got := resolveAudio(effectivePreferences{}, nil, nil, ""); got != "" {
		t.Errorf("a file with no audio resolved to %q", got)
	}
}

func TestResolveSubtitle(t *testing.T) {
	subs := subtitleTracks("ger", "eng", "pol")
	cases := []struct {
		name   string
		prefs  effectivePreferences
		memory *seriesTrackMemory
		audio  string
		tracks []models.MediaSubtitleTrack
		want   string
	}{
		// Setting a language is the switch. There is no separate enable flag
		{"a preferred language turns them on", effectivePreferences{SubtitleLanguage: "pol"}, nil, "ger", subs, "pol"},
		{"no preference means off", effectivePreferences{}, nil, "ger", subs, ""},
		{"a preference the file lacks stays off", effectivePreferences{SubtitleLanguage: "swe"}, nil, "ger", subs, ""},
		{"the series memory outranks the preference", effectivePreferences{SubtitleLanguage: "pol"}, &seriesTrackMemory{SubtitleLanguage: new("eng")}, "ger", subs, "eng"},
		// Subtitles switched off for a show stay off
		{"a remembered off stays off", effectivePreferences{SubtitleLanguage: "pol"}, &seriesTrackMemory{SubtitleLanguage: new("")}, "ger", subs, ""},
		{"foreign audio turns them on in the viewer's language", effectivePreferences{AudioLanguage: "pol", SubtitlesWhenForeignAudio: true}, nil, "jpn", subs, "pol"},
		{"audio in the viewer's own language leaves them off", effectivePreferences{AudioLanguage: "ger", SubtitlesWhenForeignAudio: true}, nil, "ger", subs, ""},
		{"the rule is inert without an audio preference", effectivePreferences{SubtitlesWhenForeignAudio: true}, nil, "jpn", subs, ""},
		{"the rule is inert when switched off", effectivePreferences{AudioLanguage: "pol"}, nil, "jpn", subs, ""},
		// With original audio the subtitle preference names the viewer's language, since "original" names none
		{"original audio reads the subtitle preference", effectivePreferences{AudioLanguage: originalAudioPreference, SubtitleLanguage: "pol", SubtitlesWhenForeignAudio: true}, nil, "jpn", subs, "pol"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, forced := resolveSubtitle(c.prefs, c.memory, c.tracks, c.audio)
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			// None of these rungs is the forced one
			if forced {
				t.Error("a full-track answer was flagged as forced")
			}
		})
	}
}

// Forced tracks hold only signs and foreign dialogue, so they come on under matching audio
func TestResolveSubtitleForcedTrack(t *testing.T) {
	forced := []models.MediaSubtitleTrack{
		{Language: new("ger"), Playable: true, Forced: true},
		{Language: new("eng"), Playable: true},
	}
	prefs := effectivePreferences{AudioLanguage: "ger"}
	got, isForced := resolveSubtitle(prefs, nil, forced, "ger")
	if got != "ger" {
		t.Errorf("got %q, want the forced German track under German audio", got)
	}
	// The answer says it means the forced kind, so a file with a full German track too cannot enable the wrong one
	if !isForced {
		t.Error("the forced answer was not flagged as forced")
	}
	// Forced tracks stay off under audio in another language
	if got, _ := resolveSubtitle(prefs, nil, forced, "eng"); got != "" {
		t.Errorf("got %q, want no forced track under English audio", got)
	}
	// An account with no language preferences has asked for nothing to come on by itself, forced included
	if got, _ := resolveSubtitle(effectivePreferences{}, nil, forced, "ger"); got != "" {
		t.Errorf("got %q, want no auto-enabled track without any preference", got)
	}
	// An explicit off for the series outranks it, forced included
	off := &seriesTrackMemory{SubtitleLanguage: new("")}
	if got, _ := resolveSubtitle(prefs, off, forced, "ger"); got != "" {
		t.Errorf("got %q, want a stored off to suppress the forced track", got)
	}
	// Full tracks beat forced ones when the viewer asked for that language outright
	both := append(forced, models.MediaSubtitleTrack{Language: new("ger"), Playable: true})
	got, isForced = resolveSubtitle(effectivePreferences{SubtitleLanguage: "ger"}, nil, both, "eng")
	if got != "ger" || isForced {
		t.Errorf("got %q forced=%v, want the full requested track", got, isForced)
	}
}

// Players cannot show image-based tracks, so they are never picked
func TestResolveSubtitleSkipsWhatCannotRender(t *testing.T) {
	tracks := []models.MediaSubtitleTrack{{Language: new("pol"), Playable: false}}
	if got, _ := resolveSubtitle(effectivePreferences{SubtitleLanguage: "pol"}, nil, tracks, "ger"); got != "" {
		t.Errorf("got %q, want no track when the only match cannot be rendered", got)
	}
}

func TestMergePreferences(t *testing.T) {
	account := effectivePreferences{AudioLanguage: "ger", SubtitleLanguage: "ger", SubtitlesWhenForeignAudio: true}
	if got := mergePreferences(account, nil); got != account {
		t.Errorf("no override changed the preferences: %+v", got)
	}
	// Libraries pinned to Japanese audio keep the account's subtitles
	got := mergePreferences(account, &libraryOverride{AudioLanguage: new("jpn")})
	if got.AudioLanguage != "jpn" || got.SubtitleLanguage != "ger" || !got.SubtitlesWhenForeignAudio {
		t.Errorf("override merged wrong: %+v", got)
	}
	// Stored empty subtitles mean none in this library, not merely unset
	got = mergePreferences(account, &libraryOverride{SubtitleLanguage: new("")})
	if !got.SubtitlesOff {
		t.Errorf("a library subtitle off was read as unset: %+v", got)
	}
}

func TestLibrarySubtitleOffSilencesEveryRung(t *testing.T) {
	prefs := mergePreferences(
		effectivePreferences{AudioLanguage: "pol", SubtitleLanguage: "pol", SubtitlesWhenForeignAudio: true},
		&libraryOverride{SubtitleLanguage: new("")},
	)
	tracks := []models.MediaSubtitleTrack{
		{Language: new("pol"), Playable: true},
		{Language: new("jpn"), Playable: true, Forced: true},
	}
	if got, _ := resolveSubtitle(prefs, nil, tracks, "jpn"); got != "" {
		t.Errorf("got %q, want the library off to silence subtitles entirely", got)
	}
	// The choice made for the series still comes first
	memory := &seriesTrackMemory{SubtitleLanguage: new("pol")}
	if got, _ := resolveSubtitle(prefs, memory, tracks, "jpn"); got != "pol" {
		t.Errorf("got %q, want the series memory to beat the library off", got)
	}
}

// Audio goes first, because the foreign-audio and forced rules both ask what is playing
func TestResolveTracksOrdersAudioFirst(t *testing.T) {
	got := resolveTracks(
		effectivePreferences{AudioLanguage: "jpn", SubtitleLanguage: "pol", SubtitlesWhenForeignAudio: true},
		nil,
		audioTracks("ger", "jpn"),
		subtitleTracks("pol"),
		"",
	)
	if got.AudioLanguage != "jpn" {
		t.Errorf("audio = %q, want jpn", got.AudioLanguage)
	}
	if got.SubtitleLanguage != "pol" {
		t.Errorf("subtitle = %q, want pol, chosen against the audio that won", got.SubtitleLanguage)
	}
}
