// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the stream session payload, whose source height is present only when the probe found a video stream

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/gin-gonic/gin"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

func TestStreamSessionCarriesSourceHeight(t *testing.T) {
	cases := []struct {
		name string
		info *transcode.MediaInfo
		want string
	}{
		{"the primary video stream's height is reported",
			&transcode.MediaInfo{Streams: []transcode.Stream{
				{CodecType: "audio", CodecName: "aac"},
				{CodecType: "video", CodecName: "h264", Width: 1920, Height: 1080},
				{CodecType: "video", CodecName: "mjpeg", Width: 600, Height: 600, AttachedPic: true},
			}}, `"source_height":1080`},
		{"an audio-only probe leaves the field out",
			&transcode.MediaInfo{Streams: []transcode.Stream{{CodecType: "audio", CodecName: "flac"}}}, ""},
		{"a failed probe leaves the field out", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(streamSessionResponse{Format: "hls", SourceHeight: sourceHeight(tc.info)})
			if err != nil {
				t.Fatal(err)
			}
			body := string(payload)
			if tc.want == "" {
				if strings.Contains(body, "source_height") {
					t.Errorf("payload carries a source height it should not: %s", body)
				}
				return
			}
			if !strings.Contains(body, tc.want) {
				t.Errorf("payload %s lacks %s", body, tc.want)
			}
		})
	}
}

// 20 Mbps sources above a 6000 kbps cap lose direct play only when the admin opted in, and the ladder stays capped
func TestDirectPlayBitrateCapGatesTheRefusal(t *testing.T) {
	heavy := &transcode.MediaInfo{BitRate: 20_000_000, Duration: 600}
	cases := []struct {
		name     string
		settings models.TranscodingSettings
		wantCap  int
		wantPlay bool
	}{
		{"cap on the ladder only", models.TranscodingSettings{MaxRemoteBitrateKbps: 6000}, 0, true},
		{"cap opted into direct play", models.TranscodingSettings{MaxRemoteBitrateKbps: 6000, DirectPlayBitrateCap: true}, 6000, false},
		{"no cap at all", models.TranscodingSettings{DirectPlayBitrateCap: true}, 0, true},
	}
	for _, tc := range cases {
		got := directPlayBitrateCap(tc.settings)
		if got != tc.wantCap {
			t.Errorf("%s: directPlayBitrateCap = %d, want %d", tc.name, got, tc.wantCap)
		}
		if fits := transcode.SourceFitsBitrate(heavy, 0, got); fits != tc.wantPlay {
			t.Errorf("%s: a 20 Mbps source direct plays = %v, want %v", tc.name, fits, tc.wantPlay)
		}
	}
}

func TestSubtitleExtractionFailureIsRetryableHTTP(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	s := f.server
	s.config = &config.Config{JWTSecret: "subtitle-test-secret"}
	s.streamAuth = map[string]streamAuthEntry{}
	s.transcoder = transcode.NewManager(transcode.ManagerConfig{
		CacheDir: t.TempDir(), FFmpegPath: filepath.Join(t.TempDir(), "missing-ffmpeg"),
		FFprobePath: filepath.Join(t.TempDir(), "missing-probe"),
	})
	t.Cleanup(func() { s.transcoder.Shutdown(context.Background()) })
	sess, err := s.transcoder.CreateSession(context.Background(), transcode.SessionOptions{
		FileID: f.fileID.String(), UserID: f.userID.String(), InputPath: filepath.Join(t.TempDir(), "movie.mkv"),
		Info: &transcode.MediaInfo{Duration: 10, Streams: []transcode.Stream{
			{CodecType: "video", CodecName: "h264", Width: 640, Height: 360},
			{Index: 1, CodecType: "subtitle", CodecName: "subrip"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.signStreamToken(streamTokenClaims{SessionID: sess.ID, FileID: f.fileID.String(), UserID: f.userID.String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/stream/:sessionId/*resource", s.serveStreamResource)
	for range 2 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/stream/"+sess.ID+"/s0/seg-0.vtt?token="+token, nil))
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d: %s", response.Code, response.Body.String())
		}
		if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Retry-After") == "" {
			t.Fatalf("failure is cacheable or not retryable: %v", response.Header())
		}
	}
}

// The film beside a fake ffmpeg that runs the given shell body, with a probe that lists one embedded text track
func subtitleTrackFixture(t *testing.T, ffmpeg string) (*playbackFixture, string) {
	t.Helper()
	f := newPlaybackFixture(t, "movie")
	media := t.TempDir()
	f.server.config = &config.Config{MediaPath: media, JWTSecret: "subtitle-test-secret"}
	f.server.streamAuth = map[string]streamAuthEntry{}
	film := filepath.Join(media, "film.mkv")
	if err := os.WriteFile(film, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET file_path = $1 WHERE id = $2`, "film.mkv", f.fileID)
	bin := t.TempDir()
	probe := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":360},{"index":1,"codec_type":"subtitle","codec_name":"subrip"}],"format":{"duration":"60","format_name":"matroska,webm"}}`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\ncat <<'JSON'\n"+probe+"\nJSON\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\n"+ffmpeg+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{
		CacheDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "ffmpeg"), FFprobePath: filepath.Join(bin, "ffprobe"),
	})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	return f, film
}

// Overlay clients load vtt_url and retry on 503, so only a track that failed to convert may end their retries
func TestTheSessionServesItsWholeSubtitleTrack(t *testing.T) {
	cases := []struct {
		name      string
		ffmpeg    string
		cached    string
		wantFirst int
		wantLater int
		wantCue   string
	}{
		{"a track the session already extracted is served whole and shifted", "exit 1",
			"WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nfirst\n\n00:00:40.000 --> 00:00:41.000\nlast\n",
			http.StatusOK, http.StatusOK, "00:00:40.500 --> 00:00:41.500\nlast"},
		{"an extraction that outlasts the wait asks back and is there for the next request",
			"sleep 1\nfor a; do out=$a; done\ncase $out in /*) printf 'WEBVTT\\n\\n00:00:03.000 --> 00:00:04.000\\nlate\\n' > \"$out\" ;; esac", "",
			http.StatusServiceUnavailable, http.StatusOK, "00:00:03.500 --> 00:00:04.500\nlate"},
		{"a track ffmpeg cannot convert is final", "exit 1", "", http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, ""},
	}
	defer func(wait time.Duration) { subtitleTrackWait = wait }(subtitleTrackWait)
	subtitleTrackWait = 200 * time.Millisecond
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, film := subtitleTrackFixture(t, tc.ffmpeg)
			s := f.server
			sess, err := s.transcoder.CreateSession(context.Background(), transcode.SessionOptions{
				FileID: f.fileID.String(), UserID: f.userID.String(), InputPath: film,
				Info: &transcode.MediaInfo{Duration: 60, Streams: []transcode.Stream{
					{CodecType: "video", CodecName: "h264", Width: 640, Height: 360},
					{Index: 1, CodecType: "subtitle", CodecName: "subrip"},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cached != "" {
				if err := os.MkdirAll(sess.Dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sess.Dir, "s0.vtt"), []byte(tc.cached), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			token, err := s.signStreamToken(streamTokenClaims{SessionID: sess.ID, FileID: f.fileID.String(), UserID: f.userID.String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.GET("/api/stream/:sessionId/*resource", s.serveStreamResource)
			get := func() *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, sessionSubtitleURL(sess.ID, 0, wholeSubtitleTrack, token)+"&subtitle_offset_ms=500", nil))
				return response
			}
			first := get()
			if first.Code != tc.wantFirst {
				t.Fatalf("first answer %d %s, want %d", first.Code, first.Body.String(), tc.wantFirst)
			}
			if wantRetry := first.Code == http.StatusServiceUnavailable; (first.Header().Get("Retry-After") != "") != wantRetry {
				t.Errorf("Retry-After %q on a %d", first.Header().Get("Retry-After"), first.Code)
			}
			later := first
			if tc.wantFirst != http.StatusOK {
				for deadline := time.Now().Add(5 * time.Second); ; {
					later = get()
					if later.Code != http.StatusServiceUnavailable || time.Now().After(deadline) {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			if later.Code != tc.wantLater {
				t.Fatalf("later answer %d %s, want %d", later.Code, later.Body.String(), tc.wantLater)
			}
			if tc.wantCue != "" && (!strings.Contains(later.Body.String(), tc.wantCue) || later.Header().Get("Content-Type") != "text/vtt; charset=utf-8") {
				t.Errorf("track lacks %q as WebVTT: %q %s", tc.wantCue, later.Header().Get("Content-Type"), later.Body.String())
			}
		})
	}
}

// The web's track element and the phone both read the direct route, and a 503 would send the phone into retries that never end
func TestADirectPlaySubtitleThatFailsToConvertIsFinal(t *testing.T) {
	f, _ := subtitleTrackFixture(t, "exit 1")
	s := f.server
	token, err := s.signStreamToken(streamTokenClaims{FileID: f.fileID.String(), UserID: f.userID.String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/subtitle", s.serveDirectSubtitle)
	for attempt := range 2 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/subtitle?idx=0&token="+token, nil))
		if response.Code != http.StatusUnprocessableEntity || response.Header().Get("Retry-After") != "" {
			t.Fatalf("attempt %d answered %d with Retry-After %q: %s", attempt, response.Code, response.Header().Get("Retry-After"), response.Body.String())
		}
	}
}

// Players buffer past the last frame, so a segment there must get a quick 404 instead of a long wait that ends in a 500
func TestSegmentsPastTheEndOfTheTracksAnswerAtOnce(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	s := f.server
	s.config = &config.Config{JWTSecret: "segment-test-secret"}
	s.streamAuth = map[string]streamAuthEntry{}
	bin := t.TempDir()
	tail := "stream_index=0|pts_time=29.960000|duration_time=0.040000\\nstream_index=1|pts_time=29.977000|duration_time=0.023000\\nstream_index=2|pts_time=78.000000|duration_time=4.000000\\n"
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nprintf '"+tail+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.transcoder = transcode.NewManager(transcode.ManagerConfig{
		CacheDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "ffmpeg"), FFprobePath: filepath.Join(bin, "ffprobe"),
	})
	t.Cleanup(func() { s.transcoder.Shutdown(context.Background()) })
	sess, err := s.transcoder.CreateSession(context.Background(), transcode.SessionOptions{
		FileID: f.fileID.String(), UserID: f.userID.String(), InputPath: filepath.Join(bin, "episode.mkv"),
		Info: &transcode.MediaInfo{Duration: 82, Streams: []transcode.Stream{
			{Index: 0, CodecType: "video", CodecName: "h264", Width: 640, Height: 360, FrameRate: 25},
			{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2},
			{Index: 2, CodecType: "subtitle", CodecName: "subrip"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.signStreamToken(streamTokenClaims{SessionID: sess.ID, FileID: f.fileID.String(), UserID: f.userID.String(), AuthSessionID: liveAuthSession(t, f.db, f.userID)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/stream/:sessionId/*resource", s.serveStreamResource)
	get := func(resource string) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/stream/"+sess.ID+"/"+resource+"?token="+token, nil).WithContext(ctx))
		return response
	}
	for _, playlist := range []string{"v0", "a0", "s0"} {
		if n := strings.Count(get(playlist+"/index.m3u8").Body.String(), "seg-"); n != 8 {
			t.Errorf("%s lists %d segments for 30 s of picture and sound, want 8", playlist, n)
		}
	}
	for _, segment := range []string{"v0/seg-8.ts", "a0/seg-8.ts", "s0/seg-8.vtt"} {
		started := time.Now()
		response := get(segment)
		if response.Code != http.StatusNotFound || time.Since(started) > 2*time.Second {
			t.Errorf("%s answered %d after %s: %s", segment, response.Code, time.Since(started).Round(time.Millisecond), response.Body.String())
		}
	}
}

// Otherwise the live player's reports are refused for a session that never existed
func TestFailedStreamStartLeavesTheLiveAttempt(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	media := f.seedMedia(t, library, "movie")
	fileID := f.seedFile(t, media, 1)
	live := f.server.registerPlaybackAttempt(f.viewer.String(), fileID.String())

	// The row exists and the viewer may reach it, but nothing is on disk under that path
	result := f.do(t, http.MethodPost, "/api/stream/sessions", fmt.Sprintf(`{"media_file_id":"%s","quality":"original"}`, fileID), f.viewerToken, false)
	if result.Code != http.StatusNotFound {
		t.Fatalf("start returned %d, want 404 for a file that is not on disk", result.Code)
	}
	if !f.server.attemptIsCurrent(f.viewer.String(), fileID.String(), live) {
		t.Error("a failed start superseded the playback that is still running")
	}
}

// Blobs without the field must keep burn-in on rather than switch it off under an admin who never chose that
func TestSubtitleBurnInDefaultsToAllowedWhenUnset(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name  string
		value *bool
		want  bool
	}{
		{"absent from an older settings blob", nil, true},
		{"explicitly allowed", &yes, true},
		{"explicitly refused", &no, false},
	}
	for _, tc := range cases {
		got := models.TranscodingSettings{SubtitleBurnIn: tc.value}.SubtitleBurnInEnabled()
		if got != tc.want {
			t.Errorf("%s: SubtitleBurnInEnabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Round-tripping through JSON is what actually loses an absent field
func TestSubtitleBurnInSurvivesAStoredBlobWithoutIt(t *testing.T) {
	var stored models.TranscodingSettings
	if err := json.Unmarshal([]byte(`{"segment_duration":4,"max_remote_height":1080}`), &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.SubtitleBurnInEnabled() {
		t.Error("an older settings blob turned burn-in off by omission")
	}
	refused := models.TranscodingSettings{SubtitleBurnIn: new(bool)}
	blob, err := json.Marshal(refused)
	if err != nil {
		t.Fatal(err)
	}
	var back models.TranscodingSettings
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatal(err)
	}
	if back.SubtitleBurnInEnabled() {
		t.Errorf("an explicit refusal did not survive the round trip: %s", blob)
	}
}

// Players step a file down by asking for a rung below it, which is what moves the session from the file itself to a transcode
func TestARungBelowTheSourceLeavesDirectPlay(t *testing.T) {
	cases := []struct {
		name       string
		quality    string
		source     int
		limit      int
		wantHeight int
		wantDirect bool
	}{
		{"the original of a source inside the cap", "original", 1080, 1080, 1080, true},
		{"a rung below the source", "720p", 1080, 1080, 720, false},
		{"the lowest rung of a 720p source", "480p", 720, 1080, 480, false},
		{"a rung the source does not reach", "1080p", 720, 1080, 1080, true},
		{"a rung equal to the source", "720p", 720, 1080, 720, true},
		{"the original of a source above the cap", "original", 2160, 1080, 1080, false},
		{"a rung above the cap", "2160p", 2160, 1080, 1080, false},
		{"a rung above a lower cap", "720p", 1080, 480, 480, false},
		{"a word that names no quality", "best", 1080, 1080, 1080, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info := &transcode.MediaInfo{Streams: []transcode.Stream{{CodecType: "video", CodecName: "h264", Width: c.source * 16 / 9, Height: c.source}}}
			height := cappedHeight(qualityHeights[c.quality], c.limit)
			if height != c.wantHeight {
				t.Errorf("session height = %d, want %d", height, c.wantHeight)
			}
			if direct := transcode.SourceFitsHeight(info, height); direct != c.wantDirect {
				t.Errorf("direct play = %v, want %v", direct, c.wantDirect)
			}
		})
	}
}

func TestHLSAudioCopyFollowsTheClientListAndTheSwitch(t *testing.T) {
	info := &transcode.MediaInfo{Streams: []transcode.Stream{
		{Index: 0, CodecType: "video", CodecName: "hevc", Width: 1920, Height: 1080},
		{Index: 1, CodecType: "audio", CodecName: "eac3", Channels: 6},
	}}
	listed := transcode.NewClientCapabilities(nil, nil, nil).WithHLSAudio([]string{"ec-3"})
	on := &Server{config: &config.Config{TranscodeHLSAudioCopy: true}}
	if got := on.hlsAudioCopyCodec(info, listed); got != "eac3" {
		t.Errorf("a client that lists ec-3 gets %q, want eac3", got)
	}
	if got := on.hlsAudioCopyCodec(info, transcode.NewClientCapabilities(nil, []string{"eac3"}, nil)); got != "" {
		t.Errorf("a client that sends no HLS list gets %q, want the AAC renditions an older app expects", got)
	}
	off := &Server{config: &config.Config{}}
	if got := off.hlsAudioCopyCodec(info, listed); got != "" {
		t.Errorf("with the switch off the session copies %q", got)
	}
}

func TestTheLimitsOfTheClientDecideHowAnAV1VideoReachesIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell probe fixture")
	}
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	router.POST("/prepare", f.server.prepareDownload)
	router.GET("/status/:media_file_id", f.server.downloadStatus)
	dir := f.server.config.MediaPath
	f.exec(`UPDATE media_files SET file_path='clip.mp4' WHERE id=$1`, ids[0])
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("av1 test video"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := `#!/bin/sh
echo '{"format":{"duration":"60","format_name":"mp4"},"streams":[{"index":0,"codec_type":"video","codec_name":"av1","profile":"Main","pix_fmt":"yuv420p","width":1080,"height":1920,"r_frame_rate":"30/1","avg_frame_rate":"30/1"},{"index":1,"codec_type":"audio","codec_name":"opus","channels":2}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: "missing-ffmpeg", FFprobePath: filepath.Join(dir, "ffprobe")})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	send := func(method, path, body string) string {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		return response.Body.String()
	}
	listed := fmt.Sprintf(`"media_file_id":%q,"video_codecs":["h264","av1"],"audio_codecs":["aac","opus"],"containers":["mp4"]`, ids[0])
	if got := send(http.MethodPost, "/session", `{`+listed+`}`); !strings.Contains(got, `"format":"hls"`) || !strings.Contains(got, `"source_height":1080`) {
		t.Errorf("a client without limits got %s, want a conversion of a 1080p source", got)
	}
	limited := listed + `,"video_limits":["av1:1080x1920:60:8"]`
	if got := send(http.MethodPost, "/session", `{`+limited+`,"quality":"1080p"}`); !strings.Contains(got, `"format":"mp4"`) {
		t.Errorf("a client whose decoder takes the video got %s, want the original", got)
	}
	for name, got := range map[string]string{
		"prepare": send(http.MethodPost, "/prepare", `{`+limited+`}`),
		"status":  send(http.MethodGet, "/status/"+ids[0].String()+"?codecs=h264,av1&audio_codecs=aac,opus&containers=mp4&video_limits=av1:1080x1920:60:8", ""),
	} {
		if !strings.Contains(got, `"source":"original"`) {
			t.Errorf("%s of the download answered %s, want the original", name, got)
		}
	}
}

func TestDirectPlaybackRecoveryKeepsTheAttemptAndForcesEncoding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell probe fixture")
	}
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	dir := f.server.config.MediaPath
	f.exec(`UPDATE media_files SET file_path='clip.mp4' WHERE id=$1`, ids[0])
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), []byte("test video"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := `#!/bin/sh
echo '{"format":{"duration":"60","format_name":"mp4"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","pix_fmt":"yuv420p","width":640,"height":360},{"index":1,"codec_type":"audio","codec_name":"aac","channels":2}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: "missing-ffmpeg", FFprobePath: filepath.Join(dir, "ffprobe"), EnableRemux: true})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	first := playbackSessionForTest(t, router, ids[0], "", http.StatusOK)
	if first.Format != "mp4" {
		t.Fatalf("expected direct play, got %s", first.Format)
	}
	body := fmt.Sprintf(`{"media_file_id":"%s","previous_attempt_id":"%s","quality":"original","force_hls":true}`, ids[0], first.AttemptID)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body)))
	var fallback streamSessionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &fallback); err != nil || fallback.Format != "hls" || fallback.AttemptID != first.AttemptID {
		t.Fatalf("unexpected fallback: %s", response.Body)
	}
	u, err := url.Parse(fallback.URL)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := f.server.parseStreamToken(u.Query().Get("token"))
	if err != nil || !claims.ForceEncode || claims.AudioCopy != "" {
		t.Fatalf("lost fallback settings in stream token: %v", err)
	}
}
