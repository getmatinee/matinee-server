// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a preferred audio language does not cost the original file on a player that switches tracks itself

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func TestAnAudioChoiceKeepsTheOriginalForAPlayerThatSwitchesTracks(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	s := f.server
	dir := t.TempDir()
	s.config = &config.Config{MediaPath: dir, JWTSecret: "review-only"}
	s.background = context.Background()
	s.streamAuth = map[string]streamAuthEntry{}
	s.transcodingSettings.set(defaultTranscodingSettings())
	if err := os.WriteFile(filepath.Join(dir, "fixture.mkv"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET file_path=$1, duration_seconds=10 WHERE id=$2`, "fixture.mkv", f.fileID)
	f.exec(`INSERT INTO media_audio_tracks(media_file_id,track_index,language,codec) VALUES ($1,1,'ger','eac3')`, f.fileID)
	f.exec(`INSERT INTO media_audio_tracks(media_file_id,track_index,language,codec,default_track) VALUES ($1,2,'eng','eac3',TRUE)`, f.fileID)
	probe := filepath.Join(dir, "ffprobe")
	data := `{"streams":[{"index":0,"codec_type":"video","codec_name":"av1","profile":"Main","pix_fmt":"yuv420p10le","width":1920,"height":1080,"avg_frame_rate":"24000/1001","r_frame_rate":"24000/1001"},{"index":1,"codec_type":"audio","codec_name":"eac3","channels":6},{"index":2,"codec_type":"audio","codec_name":"eac3","channels":6}],"format":{"duration":"10","format_name":"matroska,webm"}}`
	if err := os.WriteFile(probe, []byte("#!/bin/sh\ncat <<'JSON'\n"+data+"\nJSON\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	manager := transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir(), FFprobePath: probe, FFmpegPath: "/missing-ffmpeg"})
	t.Cleanup(func() { manager.Shutdown(context.Background()) })
	s.transcoder = manager
	session := liveAuthSession(t, f.db, f.userID)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user_id", f.userID.String()); c.Set("session_id", session); c.Next() })
	router.POST("/session", s.createStreamSession)

	german := 1
	cases := []struct {
		name     string
		switches bool
		forced   bool
		audio    []string
		want     string
	}{
		{"player switches tracks", true, false, []string{"aac", "eac3"}, "mp4"},
		{"browser cannot switch", false, false, []string{"aac", "eac3"}, "hls"},
		{"direct play failed before", true, true, []string{"aac", "eac3"}, "hls"},
		{"device cannot decode the track", true, false, []string{"aac"}, "hls"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, _ := json.Marshal(streamSessionRequest{
				MediaFileID: f.fileID.String(), Quality: "original", AudioTrackIndex: &german, SwitchesAudio: tc.switches, ForceHLS: tc.forced,
				VideoCodecs: []string{"h264", "av1"}, AudioCodecs: tc.audio, Containers: []string{"mp4", "mkv"}, VideoLimits: []string{"av1:1920x1080:60:10"},
			})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(payload)))
			var response streamSessionResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if response.Format != tc.want {
				t.Fatalf("got %s, want %s", response.Format, tc.want)
			}
		})
	}
}
