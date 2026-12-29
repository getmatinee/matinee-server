// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Callers that forget to pass capabilities must get a client that advertises nothing, never one that plays everything

package transcode

import "testing"

func TestZeroCapabilitiesAreTheLegacyClient(t *testing.T) {
	for _, caps := range []ClientCapabilities{
		{},
		NewClientCapabilities(nil, nil, nil),
		NewClientCapabilities([]string{}, []string{"  "}, []string{""}),
		ClientCapabilitiesFromParams("", "", "", ""),
	} {
		if !caps.SupportsVideoCodec("h264") || !caps.SupportsAudioCodec("aac") || !caps.SupportsContainer("mp4") {
			t.Error("a client that advertised nothing lost h264, aac or mp4")
		}
		if caps.HEVC() || caps.SupportsAudioCodec("ac3") || caps.SupportsContainer("mkv") {
			t.Error("a client that advertised nothing was granted more than the legacy set")
		}
	}
}

func TestCapabilitiesHonourWhatWasAdvertised(t *testing.T) {
	caps := NewClientCapabilities([]string{"h264", "hevc"}, []string{"aac", "ac3"}, []string{"mp4", "mkv"})
	if !caps.HEVC() || !caps.SupportsAudioCodec("ac3") || !caps.SupportsContainer("mkv") {
		t.Error("an advertised token was rejected")
	}
	// An advertised list is exhaustive, so even the default token is refused outside it
	narrow := NewClientCapabilities([]string{"hevc"}, []string{"ac3"}, []string{"mkv"})
	if narrow.SupportsVideoCodec("h264") || narrow.SupportsAudioCodec("aac") || narrow.SupportsContainer("mp4") {
		t.Error("an explicit list was widened with the legacy token")
	}
}

func TestCanonicalVideoCodec(t *testing.T) {
	cases := map[string]string{
		"h264": "h264", "H264": "h264", " avc1 ": "h264", "h.264": "h264", "x264": "h264",
		"hevc": "hevc", "h265": "hevc", "HVC1": "hevc", "hev1": "hevc", "x265": "hevc",
		"hvc1.1.6.L93.B0": "hevc", "av01": "av1", "vp09": "vp9",
		"whatever": "whatever", "": "",
	}
	for in, want := range cases {
		if got := CanonicalVideoCodec(in); got != want {
			t.Errorf("CanonicalVideoCodec(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCanonicalAudioCodec(t *testing.T) {
	cases := map[string]string{
		"aac": "aac", "AAC": "aac", "mp4a": "aac", "aac_latm": "aac",
		"ac3": "ac3", "ac-3": "ac3", "A_AC3": "ac3",
		"eac3": "eac3", "ec-3": "eac3", "e-ac-3": "eac3", "eac3-joc": "eac3",
		"dts": "dts", "dca": "dts", "dts-hd": "dts", "dtsh": "dts",
		"truehd": "truehd", "mlp": "truehd",
		"pcm": "pcm", "pcm_s16le": "pcm", "PCM_S24LE": "pcm", "pcm_bluray": "pcm",
		"flac": "flac", "opus": "opus", "alac": "alac", "mp3": "mp3",
		"newcodec": "newcodec", "": "",
	}
	for in, want := range cases {
		if got := CanonicalAudioCodec(in); got != want {
			t.Errorf("CanonicalAudioCodec(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClientCapabilitiesFromParams(t *testing.T) {
	caps := ClientCapabilitiesFromParams("hevc, h264", "AAC,,ac-3 ", "mkv,", "av1:1920x1080:30:8, broken")
	if !caps.HEVC() || !caps.SupportsVideoCodec("h264") {
		t.Error("the video list did not survive whitespace and case")
	}
	if !caps.SupportsAudioCodec("ac3") || !caps.SupportsAudioCodec("aac") {
		t.Error("the audio list did not survive empty segments")
	}
	if !caps.SupportsContainer("mkv") || caps.SupportsContainer("mp4") {
		t.Error("the container list was not taken literally")
	}
	if !CanCopyVideo(&Stream{CodecName: "av1", Width: 1280, Height: 720, FrameRate: 30, PixFmt: "yuv420p"}, caps) {
		t.Error("the limits did not survive a broken entry beside them")
	}
}

// mkv and webm both probe as "matroska,webm", so only the extension separates them
func TestContainerToken(t *testing.T) {
	cases := []struct {
		path   string
		format string
		want   string
	}{
		{"/m/film.mkv", "matroska,webm", "mkv"},
		{"/m/clip.webm", "matroska,webm", "webm"},
		{"/m/film.mp4", "mov,mp4,m4a,3gp,3g2,mj2", "mp4"},
		{"/m/film.m4v", "mov,mp4,m4a,3gp,3g2,mj2", "mp4"},
		{"/m/film.mov", "mov,mp4,m4a,3gp,3g2,mj2", "mp4"},
		{"/m/film.ts", "mpegts", "mpegts"},
		{"/m/film.avi", "avi", "avi"},
		{"/m/no-extension", "mov,mp4,m4a", "mp4"},
		{"/m/no-extension", "matroska,webm", "mkv"},
		{"/m/film.xyz", "", ""},
	}
	for _, tc := range cases {
		info := &MediaInfo{FormatName: tc.format}
		if got := ContainerToken(info, tc.path); got != tc.want {
			t.Errorf("ContainerToken(%q, %q) = %q, want %q", tc.path, tc.format, got, tc.want)
		}
	}
}

func TestHEVCSpellings(t *testing.T) {
	for _, spelling := range []string{"hevc", "h265", "hvc1", "hev1", "HEVC", " hvc1 "} {
		if !NewClientCapabilities([]string{"h264", spelling}, nil, nil).HEVC() {
			t.Errorf("a client spelling HEVC as %q was not understood", spelling)
		}
	}
	if NewClientCapabilities([]string{"h264"}, nil, nil).HEVC() {
		t.Error("an h264-only client was granted HEVC")
	}
}
