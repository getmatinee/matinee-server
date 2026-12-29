// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the media playlist rendering, above all the discontinuity mark in front of an encoder switch

package stream

import (
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/transcode"
)

func TestSegmentPlaylistMarksEncoderSwitches(t *testing.T) {
	durations := []float64{4, 4, 4, 4, 2.5}
	got := buildSegmentPlaylist(durations, 4, "seg-%d.ts", tokenQuery("tok"), []int{2, 4})
	lines := strings.Split(strings.TrimSpace(got), "\n")

	var marked []string
	for i, line := range lines {
		if line == "#EXT-X-DISCONTINUITY" {
			// The mark sits right before the EXTINF of the segment that changed encoder
			marked = append(marked, lines[i+2])
		}
	}
	if strings.Join(marked, " ") != "seg-2.ts?token=tok seg-4.ts?token=tok" {
		t.Errorf("discontinuities precede %v, want seg-2 and seg-4\n%s", marked, got)
	}
	if strings.Count(got, "#EXT-X-DISCONTINUITY") != 2 {
		t.Errorf("playlist carries %d marks, want 2\n%s", strings.Count(got, "#EXT-X-DISCONTINUITY"), got)
	}
	if !strings.HasSuffix(strings.TrimSpace(got), "#EXT-X-ENDLIST") {
		t.Error("the playlist must still end with ENDLIST")
	}
}

func TestSegmentPlaylistIgnoresSwitchesOutsideTheGrid(t *testing.T) {
	durations := []float64{4, 4, 4}
	for _, switches := range [][]int{nil, {0}, {3}, {99}} {
		got := buildSegmentPlaylist(durations, 4, "seg-%d.ts", "", switches)
		if strings.Contains(got, "#EXT-X-DISCONTINUITY") {
			t.Errorf("switches %v rendered a mark\n%s", switches, got)
		}
	}
}

// Burned-in tracks are painted into the video and have no WebVTT rendition the server could serve
func TestMasterPlaylistOmitsBurnedInSubtitles(t *testing.T) {
	sess := &transcode.Session{
		Variants: []transcode.Variant{{Name: "v0", Height: 720, Width: 1280, Bandwidth: 3000000, Codecs: "avc1.640029"}},
		Subtitles: []transcode.SubtitleRendition{
			{Name: "English", Language: "eng", Codec: "subrip"},
			{Name: "German", Language: "ger", Codec: "hdmv_pgs_subtitle", BurnIn: true},
		},
	}
	got := BuildMaster(sess, "tok", 0)
	if !strings.Contains(got, `NAME="English"`) {
		t.Errorf("the text track is missing from the master playlist:\n%s", got)
	}
	if strings.Contains(got, `NAME="German"`) {
		t.Errorf("a burned-in track was advertised as a WebVTT rendition:\n%s", got)
	}
	if !strings.Contains(got, `SUBTITLES="subs"`) {
		t.Errorf("the variant lost its subtitle group:\n%s", got)
	}
}

// The variant has to name what its audio group really holds, or a player that cannot decode it takes the stream anyway
func TestMasterPlaylistDeclaresTheCodecAndLayoutOfCopiedAudio(t *testing.T) {
	sess := &transcode.Session{
		Variants: []transcode.Variant{{Name: "v0", Height: 1080, Width: 1920, Bandwidth: 6768000, Codecs: "avc1.640028,ec-3"}},
		Audios: []transcode.AudioRendition{
			{Name: "English 5.1", Language: "eng", Default: true, Channels: 8, BitrateKbps: 768, Codec: "eac3"},
			{Name: "Deutsch", Language: "ger", Channels: 6, BitrateKbps: 640, Codec: "eac3"},
		},
	}
	got := BuildMaster(sess, "tok", 0)
	for _, want := range []string{
		`CODECS="avc1.640028,ec-3"`, `BANDWIDTH=6768000`, `AUDIO="aud"`,
		`NAME="English 5.1",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="8",URI="a0/index.m3u8?token=tok"`,
		`NAME="Deutsch",LANGUAGE="ger",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="6",URI="a1/index.m3u8?token=tok"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the master playlist lacks %s:\n%s", want, got)
		}
	}
	if strings.Count(got, "#EXT-X-STREAM-INF") != 1 || strings.Contains(got, "mp4a") {
		t.Errorf("a copied session offers one variant per rung and no AAC beside it:\n%s", got)
	}
}

func TestMasterPlaylistDropsSubtitleGroupWhenAllBurnedIn(t *testing.T) {
	sess := &transcode.Session{
		Variants:  []transcode.Variant{{Name: "v0", Height: 720, Width: 1280, Bandwidth: 3000000, Codecs: "avc1.640029"}},
		Subtitles: []transcode.SubtitleRendition{{Name: "German", Language: "ger", Codec: "dvd_subtitle", BurnIn: true}},
	}
	got := BuildMaster(sess, "tok", 0)
	if strings.Contains(got, `SUBTITLES="subs"`) || strings.Contains(got, "TYPE=SUBTITLES") {
		t.Errorf("a subtitle group was advertised with no WebVTT track behind it:\n%s", got)
	}
}

// Native players load the subtitle renditions themselves, so the offset has to reach every subtitle URL and nothing else
func TestSubtitleOffsetReachesOnlyTheSubtitleRenditions(t *testing.T) {
	sess := &transcode.Session{
		Variants:        []transcode.Variant{{Name: "v0", Height: 720, Width: 1280, Bandwidth: 3000000, Codecs: "avc1.640029"}},
		Audios:          []transcode.AudioRendition{{Name: "English", Language: "eng", Default: true}},
		Subtitles:       []transcode.SubtitleRendition{{Name: "English", Language: "eng", Codec: "subrip"}},
		SegmentDuration: 4,
	}
	master := BuildMaster(sess, "tok", -1500)
	if !strings.Contains(master, `URI="s0/index.m3u8?token=tok&subtitle_offset_ms=-1500"`) {
		t.Errorf("the subtitle rendition lost the offset:\n%s", master)
	}
	if strings.Count(master, "subtitle_offset_ms") != 1 {
		t.Errorf("the offset leaked into the audio or video URLs:\n%s", master)
	}
	if plain := BuildMaster(sess, "tok", 0); strings.Contains(plain, "subtitle_offset_ms") {
		t.Errorf("a zero offset still wrote the parameter:\n%s", plain)
	}
}
