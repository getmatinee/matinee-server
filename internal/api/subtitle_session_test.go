// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Bitmap subtitle sessions on both the direct-play and the HLS token path

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func TestBitmapSessionRoutesAndRestoresSelection(t *testing.T) {
	for _, forceHLS := range []bool{false, true} {
		name := "direct-play-capable"
		if forceHLS {
			name = "HLS-token"
		}
		t.Run(name, func(t *testing.T) {
			f := newPlaybackFixture(t, "movie")
			s := f.server
			dir := t.TempDir()
			s.config = &config.Config{MediaPath: dir, JWTSecret: "review-only"}
			s.background = context.Background()
			s.streamAuth = map[string]streamAuthEntry{}
			settings := defaultTranscodingSettings()
			s.transcodingSettings.set(settings)
			path := filepath.Join(dir, "fixture.mp4")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE media_files SET file_path=$1, duration_seconds=10 WHERE id=$2`, "fixture.mp4", f.fileID)
			f.exec(`INSERT INTO media_subtitle_tracks(media_file_id,track_index,language,codec) VALUES ($1,2,'eng','dvd_subtitle')`, f.fileID)
			f.exec(`INSERT INTO media_audio_tracks(media_file_id,track_index,language,codec) VALUES ($1,1,'eng','aac')`, f.fileID)
			probe := filepath.Join(dir, "ffprobe")
			data := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","pix_fmt":"yuv420p","width":640,"height":360,"r_frame_rate":"25/1"},{"index":1,"codec_type":"audio","codec_name":"aac","channels":2},{"index":2,"codec_type":"subtitle","codec_name":"dvd_subtitle"},{"index":3,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"eng","title":"Signs"},"disposition":{"forced":1}}],"format":{"duration":"10","format_name":"mov,mp4,m4a,3gp,3g2,mj2"}}`
			if err := os.WriteFile(probe, []byte("#!/bin/sh\ncat <<'JSON'\n"+data+"\nJSON\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			startTranscoder := func() {
				manager := transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFprobePath: probe, FFmpegPath: "/missing-ffmpeg"})
				t.Cleanup(func() { manager.Shutdown(context.Background()) })
				s.transcoder = manager
			}
			startTranscoder()
			sub, audio := 2, 1
			req := streamSessionRequest{MediaFileID: f.fileID.String(), Quality: "original", SubtitleTrackIndex: &sub, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}}
			if forceHLS {
				req.AudioTrackIndex = &audio
			}
			payload, _ := json.Marshal(req)
			session := liveAuthSession(t, f.db, f.userID)
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("user_id", f.userID.String()); c.Set("session_id", session); c.Next() })
			router.POST("/session", s.createStreamSession)
			router.GET("/api/stream/:sessionId/*resource", s.serveStreamResource)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(payload)))
			if rec.Code != 200 {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var response streamSessionResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Format != "hls" {
				t.Fatalf("explicit burn request returned %s instead of HLS", response.Format)
			}
			if len(response.Subtitles) != 1 || response.Subtitles[0].Index != 1 || !response.Subtitles[0].Forced || response.Subtitles[0].Title != "Signs" {
				t.Fatalf("HLS subtitle metadata disagrees with the text renditions: %+v", response.Subtitles)
			}
			u, _ := url.Parse(response.URL)
			claims, err := s.parseStreamToken(u.Query().Get("token"))
			if err != nil {
				t.Fatal(err)
			}
			if claims.BurnSubtitleIndex == nil || *claims.BurnSubtitleIndex != sub {
				t.Fatalf("selected subtitle missing from resurrection token: %+v", claims.BurnSubtitleIndex)
			}
			startTranscoder()
			restored := httptest.NewRecorder()
			router.ServeHTTP(restored, httptest.NewRequest(http.MethodGet, response.URL, nil))
			if restored.Code != http.StatusOK {
				t.Fatalf("restoration status %d: %s", restored.Code, restored.Body.String())
			}
			sess, ok := s.transcoder.Get(response.SessionID)
			if !ok || sess.Remux {
				t.Fatal("restoration did not recreate the encoding session")
			}
			s.transcoder.Remove(response.SessionID)
			closed := httptest.NewRecorder()
			router.ServeHTTP(closed, httptest.NewRequest(http.MethodGet, response.URL, nil))
			if closed.Code != http.StatusNotFound {
				t.Fatalf("a session its player closed answered %d", closed.Code)
			}
			for _, selection := range []int{-1, 0, 1, 3, 99} {
				req.SubtitleTrackIndex = &selection
				payload, _ := json.Marshal(req)
				rejected := httptest.NewRecorder()
				router.ServeHTTP(rejected, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(payload)))
				if rejected.Code != http.StatusUnprocessableEntity {
					t.Fatalf("index %d returned %d", selection, rejected.Code)
				}
			}
			settings.SubtitleBurnIn = new(bool)
			s.transcodingSettings.set(settings)
			req.SubtitleTrackIndex = &sub
			payload, _ = json.Marshal(req)
			rejected := httptest.NewRecorder()
			router.ServeHTTP(rejected, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(payload)))
			if rejected.Code != http.StatusUnprocessableEntity {
				t.Fatalf("disabled burn returned %d", rejected.Code)
			}

		})
	}
}
