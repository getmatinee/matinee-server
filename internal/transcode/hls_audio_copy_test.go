// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for copying AC-3 and E-AC-3 into HLS

package transcode

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func audioStream(index int, codec string, channels int) Stream {
	return Stream{Index: index, CodecType: "audio", CodecName: codec, Channels: channels, BitRate: 640000}
}

func filmWith(audio ...Stream) *MediaInfo {
	return &MediaInfo{Duration: 82, Streams: append([]Stream{{Index: 0, CodecType: "video", CodecName: "h264", Width: 1920, Height: 1080, FrameRate: 24}}, audio...)}
}

func TestAnHLSSessionCopiesAudioOnlyWhenEveryTrackSharesACodecThePlayerDecodes(t *testing.T) {
	dolby := NewClientCapabilities(nil, []string{"aac", "ac3", "eac3", "dts"}, nil).WithHLSAudio([]string{"ac-3", "ec-3", "dts"})
	cases := []struct {
		name string
		info *MediaInfo
		caps ClientCapabilities
		want string
	}{
		{"one AC-3 track", filmWith(audioStream(1, "ac3", 6)), dolby, "ac3"},
		{"two languages in E-AC-3", filmWith(audioStream(1, "eac3", 6), audioStream(2, "eac3", 2)), dolby, "eac3"},
		{"a client that lists the codec for files but not for HLS", filmWith(audioStream(1, "ac3", 6)), NewClientCapabilities(nil, []string{"aac", "ac3"}, nil), ""},
		{"a client that lists only the other codec", filmWith(audioStream(1, "eac3", 6)), ClientCapabilities{}.WithHLSAudio([]string{"ac3"}), ""},
		{"a client that sends nothing", filmWith(audioStream(1, "ac3", 6)), ClientCapabilities{}, ""},
		{"AC-3 beside an AAC commentary", filmWith(audioStream(1, "ac3", 6), audioStream(2, "aac", 2)), dolby, ""},
		{"AC-3 beside E-AC-3", filmWith(audioStream(1, "ac3", 6), audioStream(2, "eac3", 6)), dolby, ""},
		{"DTS, which MPEG-TS segments of HLS do not carry", filmWith(audioStream(1, "dts", 6)), dolby, ""},
		{"AAC, which is encoded as before", filmWith(audioStream(1, "aac", 2)), dolby, ""},
		{"a track without a channel count", filmWith(audioStream(1, "ac3", 0)), dolby, ""},
		{"a film without audio", filmWith(), dolby, ""},
		{"no probe", nil, dolby, ""},
	}
	for _, tc := range cases {
		if got := HLSAudioCopyCodec(tc.info, tc.caps); got != tc.want {
			t.Errorf("%s: copy codec = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestACopiedRenditionKeepsTheLayoutAndRateOfItsSource(t *testing.T) {
	info := filmWith(Stream{Index: 1, CodecType: "audio", CodecName: "eac3", Channels: 8, BitRate: 768000}, Stream{Index: 2, CodecType: "audio", CodecName: "eac3", Channels: 6})
	copied := buildAudioRenditions(info, nil, "eac3")
	if copied[0].Codec != "eac3" || copied[0].Channels != 8 || copied[0].BitrateKbps != 768 {
		t.Errorf("the 7.1 track became %+v, want E-AC-3 with 8 channels at 768 kbps", copied[0])
	}
	if copied[1].BitrateKbps != copiedAudioFallbackKbps {
		t.Errorf("a track without a stated rate declares %d kbps, want the fallback of %d", copied[1].BitrateKbps, copiedAudioFallbackKbps)
	}
	encoded := buildAudioRenditions(info, nil, "")
	if encoded[0].Codec != "" || encoded[0].Channels != 6 || encoded[0].BitrateKbps != 384 {
		t.Errorf("the encoded track became %+v, want AAC 5.1 at 384 kbps", encoded[0])
	}
}

func TestVariantsNameTheCopiedAudioCodecAndItsRate(t *testing.T) {
	for codec, tag := range map[string]string{"ac3": "ac-3", "eac3": "ec-3"} {
		variants := []Variant{{BitrateKbps: 3000, Codecs: "avc1.640028"}}
		declareAudio(variants, []AudioRendition{{Codec: codec, Channels: 6, BitrateKbps: 640}, {Codec: codec, Channels: 2, BitrateKbps: 192}})
		if variants[0].Codecs != "avc1.640028,"+tag || variants[0].Bandwidth != 3640000 {
			t.Errorf("%s: declared %q at %d, want %q at 3640000", codec, variants[0].Codecs, variants[0].Bandwidth, "avc1.640028,"+tag)
		}
	}
}

func TestACopiedAudioWriterCutsAtTheSegmentStartWithoutPriming(t *testing.T) {
	a := AudioRendition{StreamIndex: 2, BitrateKbps: 640, Channels: 6, Codec: "ac3"}
	joined := strings.Join(audioHLSWriterArgs("/media/in.mkv", "/cache/a0", a, 4, 385, 2), " ")
	for _, want := range []string{"-copyts -ss 1540.000000 -i /media/in.mkv", "-map 0:2 -vn -c:a copy -copypriorss 0", "-start_number 385"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	for _, encode := range []string{"-c:a aac", "-ac ", "-b:a", "-ar "} {
		if strings.Contains(joined, encode) {
			t.Errorf("a copied rendition carries the encode flag %q: %s", encode, joined)
		}
	}
}

func TestASessionCopiesWhatItWasAskedForAndFallsBackWhenTheFileDoesNotHoldIt(t *testing.T) {
	bin := t.TempDir()
	m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "missing-ffmpeg"), FFprobePath: filepath.Join(bin, "missing-ffprobe")})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	session := func(info *MediaInfo, copy string) *Session {
		t.Helper()
		sess, err := m.CreateSession(context.Background(), SessionOptions{FileID: "file", InputPath: filepath.Join(bin, "film.mkv"), Info: info, AudioCopy: copy})
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	copied := session(filmWith(audioStream(1, "eac3", 6)), "eac3")
	if copied.Audios[0].Codec != "eac3" || !strings.HasSuffix(copied.Variants[0].Codecs, ",ec-3") {
		t.Errorf("asked to copy, the session carries %q and declares %q", copied.Audios[0].Codec, copied.Variants[0].Codecs)
	}
	if want := (copied.Variants[0].BitrateKbps + 640) * 1000; copied.Variants[0].Bandwidth != want {
		t.Errorf("declared %d, want the video rate plus the 640 kbps of the copied track", copied.Variants[0].Bandwidth)
	}
	encoded := session(filmWith(audioStream(1, "eac3", 6)), "")
	if encoded.Audios[0].Codec != "" || !strings.HasSuffix(encoded.Variants[0].Codecs, ",mp4a.40.2") {
		t.Errorf("not asked to copy, the session carries %q and declares %q", encoded.Audios[0].Codec, encoded.Variants[0].Codecs)
	}
	replaced := session(filmWith(audioStream(1, "aac", 2)), "eac3")
	if replaced.Audios[0].Codec != "" || !strings.HasSuffix(replaced.Variants[0].Codecs, ",mp4a.40.2") {
		t.Errorf("a token for E-AC-3 over a file that now holds AAC gave %q and %q, want the AAC rendition", replaced.Audios[0].Codec, replaced.Variants[0].Codecs)
	}
}

func packetTimes(t *testing.T, ffprobe, path string) []float64 {
	t.Helper()
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "a", "-show_entries", "packet=pts_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var times []float64
	for line := range strings.FieldsSeq(string(out)) {
		if value, err := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64); err == nil {
			times = append(times, value)
		}
	}
	return times
}

func TestCopiedSegmentsStartWithinOneFrameOfTheGridWhereverTheWriterStarted(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG for the copied audio fixture")
	}
	ffprobe := filepath.Join(filepath.Dir(ffmpeg), "ffprobe")
	dir := t.TempDir()
	source := filepath.Join(dir, "film.mkv")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=320x180:r=25:d=26",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=26",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-c:a", "eac3", "-b:a", "384k", "-ac", "6", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v\n%s", err, out)
	}
	const seg, frame = 6.0, 1536.0 / 48000
	rendition := AudioRendition{StreamIndex: 1, Channels: 6, BitrateKbps: 384, Codec: "eac3"}
	write := func(launchSeg int) string {
		t.Helper()
		out := filepath.Join(dir, "from-"+strconv.Itoa(launchSeg))
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		args := append([]string{"-nostdin"}, audioHLSWriterArgs(source, out, rendition, seg, launchSeg, 1)...)
		if output, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("writer from segment %d: %v\n%s", launchSeg, err, output)
		}
		return out
	}
	fromStart, fromThird := write(0), write(3)

	codec, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", filepath.Join(fromThird, "seg-3.ts")).Output()
	// Transport streams list their audio once under the program and once among the streams
	if held := strings.Fields(string(codec)); err != nil || len(held) == 0 || held[0] != "eac3,6" {
		t.Fatalf("the segment holds %q (%v), want the source's eac3 with 6 channels", held, err)
	}
	if _, err := os.Stat(filepath.Join(fromThird, "seg-2.ts")); err == nil {
		t.Error("a writer launched at segment 3 wrote an earlier segment")
	}
	for _, check := range []struct {
		dir     string
		segment int
	}{{fromStart, 0}, {fromStart, 1}, {fromStart, 3}, {fromThird, 3}, {fromThird, 4}} {
		times := packetTimes(t, ffprobe, filepath.Join(check.dir, "seg-"+strconv.Itoa(check.segment)+".ts"))
		if len(times) == 0 {
			t.Fatalf("segment %d of %s holds no audio", check.segment, filepath.Base(check.dir))
		}
		start := float64(check.segment) * seg
		if first := times[0]; first < start-0.001 || first > start+2*frame {
			t.Errorf("segment %d of %s starts at %.3f, want within two frames after %.3f", check.segment, filepath.Base(check.dir), first, start)
		}
		for i := 1; i < len(times); i++ {
			if gap := times[i] - times[i-1]; math.Abs(gap-frame) > 0.002 {
				t.Fatalf("segment %d of %s has a step of %.3f s between packets, want one frame of %.3f s", check.segment, filepath.Base(check.dir), gap, frame)
			}
		}
	}
	handover := packetTimes(t, ffprobe, filepath.Join(fromThird, "seg-3.ts"))[0] - packetTimes(t, ffprobe, filepath.Join(fromStart, "seg-3.ts"))[0]
	if math.Abs(handover) > frame+0.001 {
		t.Errorf("the two writers disagree about the start of segment 3 by %.3f s, want one frame at most", handover)
	}
}
