// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Everything downstream trusts this mapping, so it is pinned against a real ffprobe payload

package transcode

import (
	"fmt"
	"testing"
)

// Abridged from ffprobe on an mkv with one h264, two audio and one subtitle track, the mapped fields kept verbatim
const probePayload = `{
  "streams": [
    {"index": 0, "codec_name": "H264", "codec_type": "video", "profile": "High", "level": 41,
     "width": 1920, "height": 1080, "pix_fmt": "YUV420P", "color_transfer": "BT709",
     "avg_frame_rate": "24000/1001", "r_frame_rate": "24000/1001", "bit_rate": "8000000",
     "disposition": {"default": 1}},
    {"index": 1, "codec_name": "aac", "codec_type": "audio", "channels": 6,
     "channel_layout": "5.1", "bit_rate": "N/A",
     "tags": {"language": "ger", "handler_name": "SoundHandler"},
     "disposition": {"default": 1}},
    {"index": 2, "codec_name": "aac", "codec_type": "audio", "channels": 2,
     "tags": {"LANGUAGE": "eng", "TITLE": "Commentary"}},
    {"index": 3, "codec_name": "subrip", "codec_type": "subtitle",
     "tags": {"language": "eng"}, "disposition": {"forced": 1}},
    {"index": 4, "codec_name": "mjpeg", "codec_type": "video",
     "disposition": {"attached_pic": 1}}
  ],
  "format": {"format_name": "matroska,webm", "duration": "5400.5", "bit_rate": "9000000",
             "tags": {"title": "Some Film"}}
}`

func TestParseProbeJSON(t *testing.T) {
	info, err := parseProbeJSON([]byte(probePayload))
	if err != nil {
		t.Fatalf("parseProbeJSON returned an error: %v", err)
	}
	if info.FormatName != "matroska,webm" || info.Duration != 5400.5 || info.BitRate != 9000000 {
		t.Fatalf("format mapped to %q %v %d", info.FormatName, info.Duration, info.BitRate)
	}
	if info.Tags["title"] != "Some Film" {
		t.Errorf("format tags = %v", info.Tags)
	}

	// Lower-cased, because every comparison downstream is written in lower case
	video := info.PrimaryVideo()
	if video == nil {
		t.Fatal("no primary video stream")
	}
	if video.CodecName != "h264" || video.PixFmt != "yuv420p" || video.ColorTransfer != "bt709" {
		t.Errorf("video mapped to codec=%q pix=%q transfer=%q", video.CodecName, video.PixFmt, video.ColorTransfer)
	}
	if video.Level != 41 || video.Height != 1080 || video.Profile != "High" {
		t.Errorf("video mapped to level=%d height=%d profile=%q", video.Level, video.Height, video.Profile)
	}
	if got := video.FrameRate; got < 23.97 || got > 23.98 {
		t.Errorf("frame rate = %v, want 24000/1001", got)
	}

	// The attached picture is a video stream to ffprobe but must never become the primary video
	if video.Index != 0 {
		t.Errorf("primary video is stream %d, want 0", video.Index)
	}

	audios := info.AudioStreams()
	if len(audios) != 2 {
		t.Fatalf("found %d audio streams, want 2", len(audios))
	}
	if audios[0].Language != "ger" || !audios[0].Default || audios[0].Channels != 6 {
		t.Errorf("first audio mapped to %+v", audios[0])
	}
	if audios[0].Title != "" {
		t.Errorf("the SoundHandler handler_name leaked into the title as %q", audios[0].Title)
	}
	// Uppercase tag keys are what matroska writes
	if audios[1].Language != "eng" || audios[1].Title != "Commentary" {
		t.Errorf("second audio mapped to language=%q title=%q", audios[1].Language, audios[1].Title)
	}
	if audios[0].BitRate != 0 {
		t.Errorf("an N/A bit rate became %d", audios[0].BitRate)
	}
}

// FLAC and Ogg put lyrics and ReplayGain on the audio stream rather than the format, and tag readers look at one map
func TestParseProbeJSONFoldsAudioTags(t *testing.T) {
	payload := `{"streams":[{"index":0,"codec_type":"audio","codec_name":"flac",
	  "tags":{"REPLAYGAIN_TRACK_GAIN":"-3.2 dB","title":"stream title"}}],
	  "format":{"format_name":"flac","tags":{"title":"format title"}}}`
	info, err := parseProbeJSON([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if info.Tags["REPLAYGAIN_TRACK_GAIN"] != "-3.2 dB" {
		t.Errorf("the stream tag was not folded in, tags = %v", info.Tags)
	}
	if info.Tags["title"] != "format title" {
		t.Errorf("a stream tag overwrote the format tag, title = %q", info.Tags["title"])
	}
}

// Raw stream files report only a stream duration, and the session grid falls apart without it
func TestParseProbeJSONFallsBackToStreamDuration(t *testing.T) {
	payload := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","duration":"12.5"}],
	  "format":{"format_name":"h264"}}`
	info, err := parseProbeJSON([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if info.Duration != 12.5 {
		t.Errorf("duration = %v, want the stream's 12.5", info.Duration)
	}
}

func TestParseProbeJSONRejectsGarbage(t *testing.T) {
	if _, err := parseProbeJSON([]byte("not json")); err == nil {
		t.Fatal("garbage ffprobe output parsed without an error")
	}
}

func TestParseNumbers(t *testing.T) {
	floats := map[string]float64{"": 0, "N/A": 0, " 3.5 ": 3.5, "nope": 0, "0": 0}
	for in, want := range floats {
		if got := parseFloat(in); got != want {
			t.Errorf("parseFloat(%q) = %v, want %v", in, got, want)
		}
	}
	ints := map[string]int{"": 0, "N/A": 0, " 42 ": 42, "3.5": 0}
	for in, want := range ints {
		if got := parseInt(in); got != want {
			t.Errorf("parseInt(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseFrameRate(t *testing.T) {
	if got := parseFrameRate("0/0", "25/1"); got != 25 {
		t.Errorf("an unset avg_frame_rate did not fall through to r_frame_rate, got %v", got)
	}
	if got := parseFrameRate("", ""); got != 0 {
		t.Errorf("parseFrameRate with nothing usable = %v, want 0", got)
	}
	if got := parseFrameRate("30/0"); got != 0 {
		t.Errorf("parseFrameRate(\"30/0\") = %v, want 0", got)
	}
}

func TestTrackTitleFromHandler(t *testing.T) {
	cases := map[string]string{
		"SoundHandler":    "",
		"SubtitleHandler": "",
		"Director's cut":  "Director's cut",
		"":                "",
	}
	for in, want := range cases {
		if got := trackTitleFromHandler(in); got != want {
			t.Errorf("trackTitleFromHandler(%q) = %q, want %q", in, got, want)
		}
	}
}

// ffprobe prints these from coded side data in the same -show_streams call, so an HDR source costs no extra probe
const hdrProbePayload = `{
  "streams": [
    {"index": 0, "codec_name": "hevc", "codec_type": "video", "width": 3840, "height": 2160,
     "pix_fmt": "yuv420p10le", "color_transfer": "smpte2084",
     "side_data_list": [
       {"side_data_type": "Mastering display metadata", "min_luminance": "50/10000", "max_luminance": "10000000/10000"},
       {"side_data_type": "Content light level metadata", "max_content": 1200, "max_average": 300}
     ]}
  ],
  "format": {"duration": "60.0", "format_name": "matroska"}
}`

func TestParseProbeJSONReadsHDRPeak(t *testing.T) {
	info, err := parseProbeJSON([]byte(hdrProbePayload))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	v := info.PrimaryVideo()
	if v == nil {
		t.Fatal("no video stream")
	}
	if v.HDRPeakNits != 1200 {
		t.Errorf("HDRPeakNits = %v, want 1200 from MaxCLL", v.HDRPeakNits)
	}
}

func TestHDRPeakNits(t *testing.T) {
	cases := []struct {
		name string
		in   []rawSideData
		want float64
	}{
		{"no side data", nil, 0},
		{"mastering display only", []rawSideData{
			{Type: "Mastering display metadata", MaxLuminance: "10000000/10000"}}, 1000},
		{"maxcll wins", []rawSideData{
			{Type: "Mastering display metadata", MaxLuminance: "40000000/10000"},
			{Type: "Content light level metadata", MaxContent: 1200}}, 1200},
		{"zero maxcll falls back", []rawSideData{
			{Type: "Content light level metadata", MaxContent: 0},
			{Type: "Mastering display metadata", MaxLuminance: "4000/1"}}, 4000},
		{"unrelated side data", []rawSideData{{Type: "Display Matrix"}}, 0},
	}
	for _, c := range cases {
		if got := hdrPeakNits(c.in); got != c.want {
			t.Errorf("%s: hdrPeakNits = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseRational(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"10000000/10000", 1000},
		{"4000/1", 4000},
		{"1500", 1500},
		{"0/0", 0},
		{"1000/0", 0},
		{"", 0},
		{"N/A", 0},
	}
	for _, c := range cases {
		if got := parseRational(c.in); got != c.want {
			t.Errorf("parseRational(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// The download decision reads hev1 from this field, and ffprobe reports mp4 tags as strings while matroska has none
func TestParseProbeJSONKeepsTheCodecTag(t *testing.T) {
	for payload, want := range map[string]string{
		`{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","codec_tag_string":"HEV1"}],"format":{}}`:         "hev1",
		`{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","codec_tag_string":"hvc1"}],"format":{}}`:         "hvc1",
		`{"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","codec_tag_string":"[0][0][0][0]"}],"format":{}}`: "[0][0][0][0]",
	} {
		info, err := parseProbeJSON([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.PrimaryVideo().CodecTag; got != want {
			t.Errorf("codec tag = %q, want %q", got, want)
		}
	}
}

// The player draws these on the seek bar, so a chapter without a length or with an unreadable time must not reach it
func TestParseProbeJSONReadsChapters(t *testing.T) {
	payload := `{"format": {"duration": "600.0"}, "streams": [], "chapters": [
		{"id": 0, "start_time": "0.000000", "end_time": "95.500000", "tags": {"title": "Opening"}},
		{"id": 1, "start_time": "95.500000", "end_time": "95.500000", "tags": {"title": "Empty"}},
		{"id": 2, "start_time": "N/A", "end_time": "300.000000", "tags": {"title": "Broken"}},
		{"id": 3, "start_time": "95.500000", "end_time": "420.000000", "tags": {"TITLE": " The heist "}},
		{"id": 4, "start_time": "420.000000", "end_time": "600.000000"}
	]}`
	info, err := parseProbeJSON([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	want := []Chapter{
		{Start: 0, End: 95.5, Title: "Opening"},
		{Start: 95.5, End: 420, Title: "The heist"},
		{Start: 420, End: 600, Title: ""},
	}
	if len(info.Chapters) != len(want) {
		t.Fatalf("chapters = %+v, want %+v", info.Chapters, want)
	}
	for i := range want {
		if info.Chapters[i] != want[i] {
			t.Errorf("chapter %d = %+v, want %+v", i, info.Chapters[i], want[i])
		}
	}
}

func TestShownChaptersDropTheOnesWrittenAtAFixedInterval(t *testing.T) {
	every := func(seconds float64, titles ...string) []Chapter {
		chapters := make([]Chapter, len(titles))
		for i, title := range titles {
			chapters[i] = Chapter{Start: float64(i) * seconds, End: float64(i+1) * seconds, Title: title}
		}
		return chapters
	}
	at := func(numbered bool, starts ...float64) []Chapter {
		chapters := make([]Chapter, len(starts))
		for i, start := range starts {
			chapters[i] = Chapter{Start: start, End: start + 60}
			if numbered {
				chapters[i].Title = fmt.Sprintf("Chapter %02d", i+1)
			}
		}
		return chapters
	}
	lastShorter := every(600, "Chapter 01", "Chapter 02", "Chapter 03", "Chapter 04")
	lastShorter[3].End = 1912.4
	cases := []struct {
		name     string
		chapters []Chapter
		shown    bool
	}{
		{"numbered chapters every five minutes", every(300, "Chapter 01", "Chapter 02", "Chapter 03", "Chapter 04"), false},
		{"unnamed chapters every ten minutes", every(600, "", "", ""), false},
		{"numbers alone", every(300, "1", "2", "3"), false},
		{"timecodes as titles", every(300, "00:00:00", "00:05:00", "00:10:00.000"), false},
		{"other languages and spellings", every(300, "Kapitel 1", "Chapitre 2", "Cap\u00edtulo 3", "Scene #4", "Chap. 5"), false},
		{"a shorter last chapter keeps the interval", lastShorter, false},
		{"starts that drift by a frame", at(false, 0, 300.04, 599.96, 900.5), false},
		{"numbered chapters at scene starts", at(true, 0, 412, 1033, 1502), true},
		{"numbered chapters at uneven starts", []Chapter{{0, 290, "Chapter 01"}, {290, 730, "Chapter 02"}, {730, 1100, "Chapter 03"}}, true},
		{"one named chapter among numbered ones", every(300, "Chapter 01", "The heist", "Chapter 03"), true},
		{"named chapters at a fixed interval", every(300, "Opening", "The heist", "Credits"), true},
		{"a title that only ends in a number is a name", every(300, "Apollo 13 lifts off", "Round 2 begins", "Se7en"), true},
		{"two chapters", every(300, "Chapter 01", "Chapter 02"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ShownChapters(tc.chapters)
			if tc.shown && len(got) != len(tc.chapters) {
				t.Errorf("shown %d of %d chapters, want all", len(got), len(tc.chapters))
			}
			if !tc.shown && len(got) != 0 {
				t.Errorf("shown %d chapters, want none", len(got))
			}
		})
	}
}
