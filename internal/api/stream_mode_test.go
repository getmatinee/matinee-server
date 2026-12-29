// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that the now-playing rows say how a stream reaches its device and why it is converted

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/diskspace"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func TestTheReasonOfAConversionIsTheFirstRuleThatForcedIt(t *testing.T) {
	info := &transcode.MediaInfo{FormatName: "matroska,webm", BitRate: 24_000_000, Duration: 60, Streams: []transcode.Stream{
		{Index: 0, CodecType: "video", CodecName: "av1", Width: 3840, Height: 2160},
		{Index: 1, CodecType: "audio", CodecName: "dts", Channels: 6},
	}}
	cases := []struct {
		name       string
		rules      directPlayRules
		wantReason string
		wantCodec  string
	}{
		{"nothing but the device", directPlayRules{}, transcode.ObstacleVideo, "av1"},
		{"a bitrate limit", directPlayRules{maxKbps: 8000}, reasonRateLimit, ""},
		{"a height limit before the bitrate", directPlayRules{maxHeight: 1080, maxKbps: 8000}, reasonHeightLimit, ""},
		{"the quality the viewer picked before the server limit", directPlayRules{askedHeight: 720, maxHeight: 720}, reasonQuality, ""},
		{"a picked audio track", directPlayRules{wantsAudioTrack: true, askedHeight: 720}, reasonAudioTrack, ""},
		{"a player that failed on the original", directPlayRules{deviceFailed: true, wantsAudioTrack: true}, reasonDevice, ""},
		{"a subtitle drawn into the picture", directPlayRules{burnsSubtitle: true, deviceFailed: true}, reasonSubtitle, ""},
	}
	for _, tc := range cases {
		if reason, codec := tc.rules.obstacle(info, "/m/film.mkv", 0, transcode.ClientCapabilities{}); reason != tc.wantReason || codec != tc.wantCodec {
			t.Errorf("%s: got %q %q, want %q %q", tc.name, reason, codec, tc.wantReason, tc.wantCodec)
		}
	}
}

func TestTheHeightLimitSparesADeviceThatNamesTheSize(t *testing.T) {
	film := func(codec, profile, transfer string) *transcode.MediaInfo {
		return &transcode.MediaInfo{FormatName: "mov,mp4", BitRate: 6_000_000, Duration: 60, Streams: []transcode.Stream{
			{Index: 0, CodecType: "video", CodecName: codec, Profile: profile, Width: 3840, Height: 2160, PixFmt: "yuv420p", FrameRate: 23.976, ColorTransfer: transfer},
			{Index: 1, CodecType: "audio", CodecName: "opus", Channels: 2},
		}}
	}
	av1 := film("av1", "Main", "bt709")
	cases := []struct {
		name       string
		info       *transcode.MediaInfo
		rules      directPlayRules
		limits     []string
		wantReason string
	}{
		{"4K AV1 in hardware", av1, directPlayRules{maxHeight: 1080}, []string{"av1:3840x2160:60:10"}, ""},
		{"4K H.264 in hardware", film("h264", "High", ""), directPlayRules{maxHeight: 1080}, []string{"h264:3840x2160:30:8"}, ""},
		{"4K HEVC in hardware", film("hevc", "Main", ""), directPlayRules{maxHeight: 1080}, []string{"hevc:3840x2160:60:10"}, ""},
		{"4K HDR on a screen without it", film("hevc", "Main", "smpte2084"), directPlayRules{maxHeight: 1080}, []string{"hevc:3840x2160:60:10"}, reasonHeightLimit},
		{"full HD in hardware", av1, directPlayRules{maxHeight: 1080}, []string{"av1:1920x1080:60:10"}, reasonHeightLimit},
		{"no word about sizes", av1, directPlayRules{maxHeight: 1080}, nil, reasonHeightLimit},
		{"a lower quality picked by the viewer", av1, directPlayRules{askedHeight: 1080, maxHeight: 1080}, []string{"av1:3840x2160:60:10"}, reasonQuality},
		{"a bitrate limit for direct play", av1, directPlayRules{maxHeight: 1080, maxKbps: 4000}, []string{"av1:3840x2160:60:10"}, reasonRateLimit},
	}
	for _, tc := range cases {
		caps := transcode.NewClientCapabilities([]string{"h264", "hevc", "av1"}, []string{"opus"}, []string{"mp4"}).WithVideoLimits(tc.limits)
		if reason, _ := tc.rules.obstacle(tc.info, "/m/film.mp4", 0, caps); reason != tc.wantReason {
			t.Errorf("%s: got %q, want %q", tc.name, reason, tc.wantReason)
		}
	}
}

func TestSessionStreamNamesTheMostTheServerChanges(t *testing.T) {
	info := &transcode.MediaInfo{BitRate: 9_000_000, Streams: []transcode.Stream{{CodecType: "video", CodecName: "hevc", Width: 1920, Height: 800}}}
	copied := transcode.AudioRendition{Codec: "eac3"}
	cases := []struct {
		name       string
		sess       *transcode.Session
		wantKind   string
		wantCodec  string
		wantHeight int
	}{
		{"picture and sound untouched", &transcode.Session{Info: info, Remux: true, Audios: []transcode.AudioRendition{copied}}, streamContainer, "hevc", 800},
		{"one track encoded", &transcode.Session{Info: info, Remux: true, Audios: []transcode.AudioRendition{copied, {}}}, streamAudio, "hevc", 800},
		{"picture encoded", &transcode.Session{Info: info, Variants: []transcode.Variant{{Width: 1280, Height: 534}}}, streamVideo, "h264", 534},
	}
	for _, tc := range cases {
		if got := sessionStream(tc.sess, 0); got.Kind != tc.wantKind || got.VideoCodec != tc.wantCodec || got.Height != tc.wantHeight {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
}

func TestNowPlayingTellsHowTheStreamReachesTheDevice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell probe fixture")
	}
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	router.GET("/stream/:sessionId/*resource", f.server.serveStreamResource)
	dir := f.server.config.MediaPath
	f.exec(`UPDATE media_files SET file_path='clip.mp4' WHERE id=$1`, ids[0])
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("av1 test video"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := `#!/bin/sh
echo '{"format":{"duration":"60","format_name":"mp4","bit_rate":"9000000"},"streams":[{"index":0,"codec_type":"video","codec_name":"av1","profile":"Main","pix_fmt":"yuv420p","width":1920,"height":1080,"r_frame_rate":"30/1","avg_frame_rate":"30/1"},{"index":1,"codec_type":"audio","codec_name":"opus","channels":2}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	restart := func() {
		f.server.streamModes = streamModes{}
		f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: "missing-ffmpeg", FFprobePath: filepath.Join(dir, "ffprobe")})
	}
	restart()
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, paused, last_played_at, updated_at)
		VALUES ($1, $2, 20, FALSE, FALSE, NOW(), NOW())`, f.userID, ids[0])

	playing := func() *streamMode {
		t.Helper()
		entries, err := f.server.nowPlayingEntries()
		if err != nil || len(entries) != 1 {
			t.Fatalf("now playing: %d entries, %v", len(entries), err)
		}
		return entries[0].Stream
	}
	if got := playing(); got != nil {
		t.Fatalf("a playback without a stream of this server claims %+v", got)
	}
	start := func(limits string) string {
		t.Helper()
		body := fmt.Sprintf(`{"media_file_id":%q,"video_codecs":["h264","av1"],"audio_codecs":["aac","opus"],"containers":["mp4"]%s}`, ids[0], limits)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body)))
		var started streamSessionResponse
		if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil || started.URL == "" {
			t.Fatalf("no stream started: %d %s", response.Code, response.Body.String())
		}
		return strings.TrimPrefix(started.URL, "/api")
	}

	start(`,"video_limits":["av1:1920x1080:60:8"]`)
	if got := playing(); got == nil || got.Kind != streamOriginal || got.Reason != "" || got.VideoCodec != "av1" || got.Height != 1080 || got.BitrateKbps != 9000 {
		t.Errorf("a device that plays the file shows %+v, want the original", got)
	}
	converted := func(when string) {
		t.Helper()
		if got := playing(); got == nil || got.Kind != streamVideo || got.Reason != transcode.ObstacleVideo || got.ReasonCodec != "av1" || got.VideoCodec != "h264" || got.Height != 1080 {
			t.Errorf("%s the device that cannot play av1 shows %+v, want a conversion because of av1", when, got)
		}
	}
	url := start("")
	converted("at the start")

	restart()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, url, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("the stream did not survive a restart: %d %s", response.Code, response.Body.String())
	}
	converted("after a restart")
}

func TestMediaStorageCountsEachVolumeOnceAndSkipsTheOneThatHangs(t *testing.T) {
	f, root := newPregenFixture(t)
	library := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'Volumes', 'movie')`, library)
	for i, folder := range []string{"films", "series", "archive", "dead"} {
		f.exec(`INSERT INTO library_paths (id, library_id, path, priority) VALUES ($1, $2, $3, $4)`, uuid.New(), library, folder, i)
	}
	replaceSeam(t, &healthProbeTimeout, 200*time.Millisecond)
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	replaceSeam(t, &volumeUsage, func(path string) (diskspace.Usage, error) {
		switch path {
		case filepath.Join(root, "archive"):
			return diskspace.Usage{Volume: "archive", Free: 30 * gib, Total: 100 * gib}, nil
		case filepath.Join(root, "dead"):
			close(entered)
			<-release
		}
		return diskspace.Usage{Volume: "media", Free: 10 * gib, Total: 200 * gib}, nil
	})
	if free, total := f.server.mediaVolumeSpace(t.Context()); free != 40*gib || total != 300*gib {
		t.Errorf("free %d of %d GiB, want 40 of 300", free/gib, total/gib)
	}
	// The hung probe has read the seam once it is inside, so the cleanup should restore it without a race
	<-entered
}
