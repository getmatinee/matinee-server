// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the audio download negotiation between advertised codecs, the aac rendition and the raw file

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestDownloadAudioRenditionFollowsClientCodecs(t *testing.T) {
	flac := &transcode.MediaInfo{FormatName: "flac", Streams: []transcode.Stream{{CodecType: "audio", CodecName: "flac"}}}
	mp3 := &transcode.MediaInfo{FormatName: "mp3", Streams: []transcode.Stream{{CodecType: "audio", CodecName: "mp3"}}}
	film := &transcode.MediaInfo{FormatName: "matroska", Streams: []transcode.Stream{
		{CodecType: "video", CodecName: "h264", Height: 1080}, {CodecType: "audio", CodecName: "flac"},
	}}
	cases := []struct {
		name       string
		requested  int
		info       *transcode.MediaInfo
		path       string
		audio      []string
		wantKbps   int
		wantCompat bool
	}{
		{"a client that advertises nothing keeps the original", 0, flac, "a.flac", nil, 0, false},
		{"an aac-only client gets the compat rendition", 0, flac, "a.flac", []string{"aac"}, compatAudioKbps, true},
		{"a requested bitrate stays the rendition the client cannot avoid", 128, flac, "a.flac", []string{"aac"}, 128, true},
		{"a client that decodes the original keeps it", 0, mp3, "a.mp3", []string{"aac", "mp3"}, 0, false},
		{"a requested bitrate without a codec conflict is optional", 128, mp3, "a.mp3", []string{"aac", "mp3"}, 128, false},
		{"a film is not an audio download", 0, film, "a.mkv", []string{"aac"}, 0, false},
		{"an unprobed file keeps the original", 0, nil, "a.flac", []string{"aac"}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps := transcode.NewClientCapabilities(nil, tc.audio, nil)
			kbps, compat := downloadAudioRendition(tc.requested, tc.info, tc.path, caps)
			if kbps != tc.wantKbps || compat != tc.wantCompat {
				t.Errorf("downloadAudioRendition = %d, %v, want %d, %v", kbps, compat, tc.wantKbps, tc.wantCompat)
			}
		})
	}
}

func TestAudioDownloadWithoutRenditionAnswersPrepareHint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	filePath := filepath.Join(dir, "track.flac")
	if err := os.WriteFile(filePath, []byte("fLaC"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := &Server{config: &config.Config{MetadataCachePath: filepath.Join(dir, "cache")}}
	fileID := uuid.New()

	cases := []struct {
		name     string
		kbps     int
		compat   bool
		wantCode int
	}{
		{"a client that cannot decode the original is told to prepare", compatAudioKbps, true, http.StatusConflict},
		{"an optional rendition falls back to the original", 128, false, http.StatusOK},
		{"no rendition wanted serves the original", 0, false, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/media-files/"+fileID.String()+"/download", nil)
			server.serveAudioDownload(c, fileID, filePath, "track.flac", "flac", tc.kbps, tc.compat)
			if recorder.Code != tc.wantCode {
				t.Fatalf("answered %d, want %d: %s", recorder.Code, tc.wantCode, recorder.Body.String())
			}
			if tc.wantCode == http.StatusOK && recorder.Body.String() != "fLaC" {
				t.Errorf("served %q instead of the original bytes", recorder.Body.String())
			}
		})
	}
}

// Refuses a file the caller may not see, so a phone cannot learn a hidden file's size
func TestDownloadEstimateSumsTheSourceSizes(t *testing.T) {
	f := newAuthzFixture(t)
	granted := uuid.New()
	hidden := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'est-granted', 'movie')`, granted)
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'est-hidden', 'movie')`, hidden)
	f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, granted, f.viewer)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM libraries WHERE id IN ($1, $2)`, granted, hidden)
	})
	var visible []string
	for i, size := range []int64{1500, 2500} {
		mediaID := uuid.New()
		fileID := uuid.New()
		f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Est', 'movie')`, mediaID, granted)
		f.exec(`INSERT INTO media_files (id, media_id, file_path, file_size) VALUES ($1, $2, $3, $4)`,
			fileID, mediaID, fmt.Sprintf("video/est-%d.mkv", i), size)
		visible = append(visible, fileID.String())
	}
	secretMedia := uuid.New()
	secretFile := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Secret', 'movie')`, secretMedia, hidden)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, file_size) VALUES ($1, $2, 'video/secret.mkv', 9000)`, secretFile, secretMedia)

	body := fmt.Sprintf(`{"media_file_ids":["%s","%s"]}`, visible[0], visible[1])
	rec := f.do(t, http.MethodPost, "/api/downloads/estimate", body, f.viewerToken, false)
	var answer struct {
		Bytes int64            `json:"bytes"`
		Files map[string]int64 `json:"files"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil || answer.Bytes != 4000 {
		t.Errorf("estimate answered %d: %s", rec.Code, rec.Body.String())
	}
	if answer.Files[visible[0]] != 1500 || answer.Files[visible[1]] != 2500 || len(answer.Files) != 2 {
		t.Errorf("each file's size is what a phone frees when that file leaves, got %v", answer.Files)
	}
	body = fmt.Sprintf(`{"media_file_ids":["%s","%s"]}`, visible[0], secretFile)
	if code := f.do(t, http.MethodPost, "/api/downloads/estimate", body, f.viewerToken, false).Code; code != http.StatusNotFound {
		t.Errorf("an estimate over a hidden file answered %d, want 404", code)
	}
}

func TestDownloadStatusRecognizesOriginalWithoutPreparing(t *testing.T) {
	f, router, ids := streamAdmissionFixture(t, 0, 1)
	router.POST("/prepare", f.server.prepareDownload)
	router.GET("/status/:media_file_id", f.server.downloadStatus)
	for _, route := range []string{"/status/" + ids[0].String(), "/prepare"} {
		method := http.MethodGet
		if route == "/prepare" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, route, strings.NewReader(fmt.Sprintf(`{"media_file_id":%q}`, ids[0].String())))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"source":"original"`) || !strings.Contains(rec.Body.String(), `"status":"ready"`) {
			t.Errorf("%s returned %d: %s", route, rec.Code, rec.Body.String())
		}
	}
}

func TestAudioPreparationDoesNotAcceptUnavailableWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server := &Server{background: ctx, config: &config.Config{MetadataCachePath: t.TempDir()}}
	server.transcodingSettings.set(defaultTranscodingSettings())
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/prepare", nil)
	server.prepareAudioDownload(c, uuid.New(), "track.flac", 128, &transcode.MediaInfo{BitRate: 900000}, true)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unavailable render returned %d, headers %v: %s", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestDownloadVariantRetagsAnHev1Original(t *testing.T) {
	phone := transcode.NewClientCapabilities([]string{"h264", "hevc"}, []string{"aac"}, []string{"mp4", "mkv"})
	film := func(tag string, extraAudio ...transcode.Stream) *transcode.MediaInfo {
		streams := []transcode.Stream{
			{Index: 0, CodecType: "video", CodecName: "hevc", CodecTag: tag, PixFmt: "yuv420p", Profile: "Main", Level: 120, Height: 1080},
			{Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2, Language: "ger", Default: true},
		}
		return &transcode.MediaInfo{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", Streams: append(streams, extraAudio...)}
	}
	english := transcode.Stream{Index: 2, CodecType: "audio", CodecName: "aac", Channels: 2, Language: "eng"}
	cases := []struct {
		name         string
		info         *transcode.MediaInfo
		maxHeight    int
		lang         string
		caps         transcode.ClientCapabilities
		wantRemux    bool
		wantOriginal bool
	}{
		{"an hvc1 original goes out unchanged", film("hvc1"), 0, "", phone, false, true},
		{"an hev1 original is never sent unchanged", film("hev1"), 0, "", phone, true, false},
		{"a height above the source still remuxes", film("hev1"), 2160, "", phone, true, false},
		{"a second audio language renders instead", film("hev1", english), 0, "eng", phone, false, false},
		{"a height below the source renders instead", film("hev1"), 720, "", phone, false, false},
		{"a client without hevc renders instead", film("hev1"), 0, "", transcode.NewClientCapabilities([]string{"h264"}, []string{"aac"}, []string{"mp4"}), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := downloadVariant(tc.maxHeight, tc.lang, tc.caps, tc.info, "film.mp4")
			if v.Remux != tc.wantRemux {
				t.Errorf("Remux = %v, want %v in %+v", v.Remux, tc.wantRemux, v)
			}
			if v.Remux && v != (transcode.DownloadVariant{Remux: true}) {
				t.Errorf("the remux variant %+v carries request details that would split one artifact into many", v)
			}
			if got := downloadUsesOriginal("film.mp4", tc.info, v, tc.caps); got != tc.wantOriginal {
				t.Errorf("downloadUsesOriginal = %v, want %v", got, tc.wantOriginal)
			}
		})
	}
}

func TestDownloadSubtitlesListTextTracksOnly(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"film.en.srt", "film.de.forced.srt", "other.fr.srt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	video := filepath.Join(dir, "film.mkv")
	info := &transcode.MediaInfo{Streams: []transcode.Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 1, CodecType: "audio", CodecName: "aac"},
		{Index: 2, CodecType: "subtitle", CodecName: "hdmv_pgs_subtitle", Language: "eng"},
		{Index: 3, CodecType: "subtitle", CodecName: "subrip", Language: "ger", Title: "Deutsch", Default: true},
		{Index: 4, CodecType: "subtitle", CodecName: "ass", Language: "eng", Title: "Signs", Forced: true},
	}}
	fileID := uuid.New()
	url := func(i int) string { return fmt.Sprintf("/api/downloads/subtitles/%s/%d", fileID, i) }
	want := []directPlaySubtitle{
		{Index: 1, Language: "ger", Title: "Deutsch", Default: true, URL: url(1)},
		{Index: 2, Language: "eng", Title: "Signs", Forced: true, URL: url(2)},
		{Index: 3, Language: "de", Title: "Deutsch (Forced)", Forced: true, URL: url(3)},
		{Index: 4, Language: "en", Title: "English", URL: url(4)},
	}
	got := downloadSubtitles(fileID, video, info)
	if len(got) != len(want) {
		t.Fatalf("downloadSubtitles = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("track %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	for name, sources := range map[string]struct {
		path string
		info *transcode.MediaInfo
	}{
		"an audio file":    {filepath.Join(dir, "film.m4b"), info},
		"an unprobed file": {video, nil},
	} {
		if got := downloadSubtitles(fileID, sources.path, sources.info); got == nil || len(got) != 0 {
			t.Errorf("%s listed %#v, want an empty list", name, got)
		}
	}
}

func TestDownloadSubtitleURLAnswersBehindTheDownloadAuth(t *testing.T) {
	f := newAuthzFixture(t)
	fileID := f.seedFile(t, f.seedMedia(t, f.seedLibrary(t, false), "movie"), 1)
	info := &transcode.MediaInfo{Streams: []transcode.Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 1, CodecType: "subtitle", CodecName: "subrip", Language: "eng"},
	}}
	subs := downloadSubtitles(fileID, filepath.Join(t.TempDir(), "film.mkv"), info)
	if len(subs) != 1 {
		t.Fatalf("downloadSubtitles = %+v, want the one text track", subs)
	}
	if recorder := f.do(t, http.MethodGet, subs[0].URL, "", "", false); recorder.Code != http.StatusUnauthorized {
		t.Errorf("an anonymous request answered %d, want 401", recorder.Code)
	}
	recorder := f.do(t, http.MethodGet, subs[0].URL, "", f.viewerToken, false)
	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), "Media file not found") {
		t.Errorf("a file outside the viewer's libraries answered %d %s, want the download's own 404", recorder.Code, recorder.Body.String())
	}
}

func TestDownloadStatusListsSubtitlesBeforeTheRenderExists(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	dir := t.TempDir()
	f.server.config = &config.Config{MediaPath: dir, MetadataCachePath: t.TempDir(), JWTSecret: "status-test-secret"}
	f.server.background = context.Background()
	if err := os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET file_path=$1, duration_seconds=10 WHERE id=$2`, "film.mkv", f.fileID)
	data := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","pix_fmt":"yuv420p","width":640,"height":360},{"index":1,"codec_type":"audio","codec_name":"aac","channels":2},{"index":2,"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle"},{"index":3,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"ger"}}],"format":{"duration":"10","format_name":"matroska,webm"}}`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\ncat <<'JSON'\n"+data+"\nJSON\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user_id", f.userID.String()); c.Next() })
	router.GET("/status/:media_file_id", f.server.downloadStatus)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status/"+f.fileID.String()+"?max_height=360&codecs=h264", nil))
	want := fmt.Sprintf(`"subtitles":[{"index":1,"language":"ger","title":"Deutsch","forced":false,"default":false,"url":"/api/downloads/subtitles/%s/1"}]`, f.fileID)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"none"`) || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("status of an unrendered video answered %d %s, want none with %s", rec.Code, rec.Body.String(), want)
	}
}

func TestDownloadSubtitleAnswersFromTheBackgroundExtraction(t *testing.T) {
	cases := []struct {
		name       string
		ffmpeg     string
		wantFirst  int
		wantRetry  bool
		wantSecond int
	}{
		{"a quick extraction answers the WebVTT at once", "for a; do out=$a; done\nprintf 'WEBVTT\\n\\n' > \"$out\"", http.StatusOK, false, http.StatusOK},
		{"a slow extraction answers processing and the file later", "sleep 1\nfor a; do out=$a; done\nprintf 'WEBVTT\\n\\n' > \"$out\"", http.StatusAccepted, true, http.StatusOK},
		{"a failed extraction answers its back-off", "exit 1", http.StatusServiceUnavailable, true, http.StatusServiceUnavailable},
	}
	defer func(wait time.Duration) { subtitleTrackWait = wait }(subtitleTrackWait)
	subtitleTrackWait = 300 * time.Millisecond
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackFixture(t, "movie")
			dir := t.TempDir()
			f.server.config = &config.Config{MediaPath: dir, MetadataCachePath: t.TempDir(), JWTSecret: "subtitle-test-secret"}
			f.server.background = context.Background()
			if err := os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE media_files SET file_path=$1 WHERE id=$2`, "film.mkv", f.fileID)
			data := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264"},{"index":1,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"eng"}}],"format":{"duration":"10","format_name":"matroska,webm"}}`
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\ncat <<'JSON'\n"+data+"\nJSON\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\n"+tc.ffmpeg+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("user_id", f.userID.String()); c.Next() })
			router.GET("/subtitles/:media_file_id/:index", f.server.downloadSubtitle)
			get := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/subtitles/"+f.fileID.String()+"/0", nil))
				return rec
			}
			first := get()
			if first.Code != tc.wantFirst || (first.Header().Get("Retry-After") != "") != tc.wantRetry {
				t.Fatalf("first answer %d Retry-After %q, want %d with retry %v", first.Code, first.Header().Get("Retry-After"), tc.wantFirst, tc.wantRetry)
			}
			if tc.wantFirst == http.StatusServiceUnavailable {
				if retry, _ := strconv.Atoi(first.Header().Get("Retry-After")); retry < 60 {
					t.Errorf("Retry-After = %d s, want the back-off of the failed extraction", retry)
				}
			}
			deadline := time.Now().Add(5 * time.Second)
			second := get()
			for second.Code == http.StatusAccepted && time.Now().Before(deadline) {
				second = get()
			}
			if second.Code != tc.wantSecond {
				t.Fatalf("later answer %d %s, want %d", second.Code, second.Body.String(), tc.wantSecond)
			}
			if second.Code == http.StatusOK {
				if ct := second.Header().Get("Content-Type"); ct != "text/vtt; charset=utf-8" || !strings.HasPrefix(second.Body.String(), "WEBVTT") {
					t.Errorf("answered %q %q, want the WebVTT file", ct, second.Body.String())
				}
			}
		})
	}
}
