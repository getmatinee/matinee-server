// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sustained HTTP playback shares a real server with scanning, downloads and season analysis

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func TestServerPlaybackWithBackgroundJobs(t *testing.T) {
	value := os.Getenv("MATINEE_TEST_SOAK_DURATION")
	if value == "" {
		t.Skip("set MATINEE_TEST_SOAK_DURATION and MATINEE_TEST_MEDIA for the isolated server workload")
	}
	t.Cleanup(func() {
		for _, name := range []string{"memory.peak", "memory.events", "cpu.stat", "io.stat"} {
			if data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", name)); err == nil {
				t.Logf("cgroup %s: %s", name, strings.TrimSpace(string(data)))
			}
		}
	})
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 10*time.Second || duration > 2*time.Hour {
		t.Fatal("soak duration must be between 10s and 2h")
	}
	input := os.Getenv("MATINEE_TEST_MEDIA")
	if input == "" {
		t.Fatal("MATINEE_TEST_MEDIA must name a video with at least 110 seconds and two audio tracks")
	}
	var toolPaths []string
	for _, key := range []string{"MATINEE_TEST_FFMPEG", "MATINEE_TEST_FFPROBE"} {
		if path := os.Getenv(key); path != "" {
			toolPaths = append(toolPaths, filepath.Dir(path))
		}
	}
	toolPaths = append(toolPaths, os.Getenv("PATH"))
	t.Setenv("PATH", strings.Join(toolPaths, string(os.PathListSeparator)))
	info, err := transcode.Probe(t.Context(), transcode.FFprobeBin, input)
	if err != nil || info.Duration < 110 || info.PrimaryVideo() == nil || len(info.AudioStreams()) < 2 {
		t.Fatalf("unsuitable media fixture: %v", err)
	}
	f := newAuthzFixture(t)
	root := t.TempDir()
	mediaRoot := filepath.Join(root, "media")
	seasonDir := filepath.Join(mediaRoot, "Soak Show", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(root, "source.mkv")
	source, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	copyFile, err := os.Create(copyPath)
	if err != nil {
		source.Close()
		t.Fatal(err)
	}
	_, copyErr := io.Copy(copyFile, source)
	source.Close()
	closeErr := copyFile.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy fixture: %v %v", copyErr, closeErr)
	}
	addEpisode := func(n int) (string, error) {
		path := filepath.Join(seasonDir, fmt.Sprintf("Soak Show S01E%02d.mkv", n))
		if err := os.Link(copyPath, path); err != nil {
			return "", err
		}
		body := fmt.Sprintf("<episodedetails><title>Episode %d</title><season>1</season><episode>%d</episode></episodedetails>", n, n)
		if err := os.WriteFile(strings.TrimSuffix(path, ".mkv")+".en.srt", []byte("1\n00:00:00,000 --> 00:00:05,000\nSoak subtitle\n"), 0o644); err != nil {
			return "", err
		}
		return path, os.WriteFile(strings.TrimSuffix(path, ".mkv")+".nfo", []byte(body), 0o644)
	}
	if err := os.WriteFile(filepath.Join(mediaRoot, "Soak Show", "tvshow.nfo"), []byte("<tvshow><title>Soak Show</title></tvshow>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if _, err := addEpisode(i); err != nil {
			t.Fatal(err)
		}
	}
	encoder := os.Getenv("MATINEE_TEST_ENCODER")
	if encoder != "" && encoder != "software" && encoder != "nvenc" {
		t.Fatal("MATINEE_TEST_ENCODER must be software or nvenc")
	}
	hardware := encoder == "nvenc"
	f.server = NewServer(&config.Config{
		JWTSecret: "authz-test-secret", MediaPath: mediaRoot,
		MetadataCachePath: filepath.Join(root, "metadata"), HLSCachePath: filepath.Join(root, "hls"),
		BrandingPath: filepath.Join(root, "branding"), PluginsPath: filepath.Join(root, "plugins"),
		SegmentDuration: 2, TranscodeMaxJobs: 2, TranscodeMaxLiveWriters: 4, TranscodeHWProbe: hardware,
		TranscodeAheadHigh: 4, TranscodeAheadLow: 2, TranscodeSeekThreshold: 6,
		DownloadMaxConcurrent: 1, DownloadAudioMaxConcurrent: 1,
	}, f.db)
	serverCtx, cancelServer := context.WithCancel(context.Background())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	serverDone := make(chan error, 1)
	go func() { serverDone <- f.server.Start(serverCtx, address) }()
	t.Cleanup(func() {
		started := time.Now()
		cancelServer()
		select {
		case err := <-serverDone:
			if err != nil {
				t.Errorf("server shutdown: %v", err)
			}
			t.Logf("Server shutdown completed in %s", time.Since(started))
		case <-time.After(65 * time.Second):
			t.Error("server did not drain within its shutdown budget")
		}
	})
	client := &http.Client{Timeout: 35 * time.Second}
	base := "http://" + address
	ctx, cancel := context.WithTimeout(t.Context(), duration+5*time.Minute)
	defer cancel()
	call := func(method, path string, body any, token string, want ...int) ([]byte, error) {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		data, err = io.ReadAll(io.LimitReader(response.Body, 16<<20))
		if err != nil {
			return nil, err
		}
		if slices.Contains(want, response.StatusCode) {
			return data, nil
		}
		return nil, fmt.Errorf("%s %s returned %d: %.500s", method, strings.Split(path, "?")[0], response.StatusCode, data)
	}
	for tries := 0; ; tries++ {
		if _, err := call("GET", "/api/public/config", nil, "", 200); err == nil {
			break
		} else if tries == 100 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	settings := defaultTranscodingSettings()
	settings.SegmentDuration = 2
	settings.HWAccelOverride = "software"
	if hardware {
		settings.HWAccelOverride = "nvenc"
	}
	if _, err := call("PUT", "/api/settings/transcoding", settings, f.adminToken, 200); err != nil {
		t.Fatal(err)
	}
	if hardware && f.server.transcoder.Capabilities().Selected != transcode.HWNVENC {
		t.Fatal("T4 workload requires NVENC")
	}
	lookup := false
	data, err := call("POST", "/api/libraries", LibraryRequest{
		Name: "Soak library", LibraryType: "tv", Paths: []string{mediaRoot},
		MetadataSettings: &models.MetadataLibrarySettings{LookupsEnabled: &lookup},
	}, f.adminToken, 201)
	if err != nil {
		t.Fatal(err)
	}
	var library models.Library
	if err := json.Unmarshal(data, &library); err != nil {
		t.Fatal(err)
	}
	scan := func() error {
		data, err := call("POST", "/api/libraries/"+library.ID.String()+"/scan", nil, f.adminToken, 202)
		if err != nil {
			return err
		}
		var queued struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(data, &queued); err != nil {
			return err
		}
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			data, err := call("GET", "/api/libraries/"+library.ID.String()+"/jobs/"+queued.JobID, nil, f.adminToken, 200)
			if err != nil {
				return err
			}
			var job models.LibraryJob
			if err := json.Unmarshal(data, &job); err != nil {
				return err
			}
			if job.Status == "completed" {
				return nil
			}
			if job.Status == "failed" || job.Status == "cancelled" {
				return fmt.Errorf("scan %s: %v", job.Status, job.Logs)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("scan did not finish within one minute")
	}
	if err := scan(); err != nil {
		t.Fatal(err)
	}
	var files []string
	var mediaID string
	rows, err := f.db.QueryContext(ctx, `SELECT mf.id, mf.media_id FROM media_files mf JOIN media m ON m.id=mf.media_id WHERE m.library_id=$1 ORDER BY mf.file_path`, library.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var file string
		if err := rows.Scan(&file, &mediaID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if len(files) != 4 {
		t.Fatalf("scanner indexed %d files, want 4", len(files))
	}
	type viewer struct {
		id    uuid.UUID
		token string
	}
	viewers := []viewer{{f.viewer, f.viewerToken}}
	for i := 1; i < 4; i++ {
		id := uuid.New()
		name := "soak-" + id.String()
		f.exec(`INSERT INTO users(id,username,email,password_hash) VALUES($1,$2,$3,'x')`, id, name, name+"@example.test")
		viewers = append(viewers, viewer{id, issueTestSession(t, f.server, id, name, false, "").Token})
	}
	for _, viewer := range viewers {
		f.exec(`INSERT INTO library_permissions(library_id,user_id) VALUES($1,$2)`, library.ID, viewer.id)
	}
	end := time.Now().Add(duration)
	var segments, rounds, starts atomic.Int64
	results := make(chan error, 5)
	for i, viewer := range viewers {
		go func() {
			run := func() error {
				file := files[i]
				var playback streamSessionResponse
				var prefix, query, streamToken string
				start := func() error {
					data, err := call("POST", "/api/stream/sessions", streamSessionRequest{MediaFileID: file, Quality: "1080p"}, viewer.token, 200)
					if err != nil {
						return err
					}
					if err := json.Unmarshal(data, &playback); err != nil {
						return err
					}
					if playback.SessionID == "" {
						return fmt.Errorf("viewer %d did not receive HLS", i)
					}
					parsed, err := url.Parse(playback.URL)
					if err != nil {
						return err
					}
					query = "?" + parsed.RawQuery
					streamToken = parsed.Query().Get("token")
					prefix = "/api/stream/" + playback.SessionID + "/"
					_, err = call("GET", playback.URL, nil, viewer.token, 200)
					if err == nil {
						starts.Add(1)
					}
					return err
				}
				if err := start(); err != nil {
					return err
				}
				defer func() { _, _ = call("DELETE", "/api/stream/sessions/"+playback.SessionID, nil, viewer.token, 200) }()
				for step := 0; time.Now().Before(end); step++ {
					segment := step % 50
					audio := (step / 30) % 2
					// Fresh sessions keep the short fixture exercising encoders throughout the workload
					if step > 0 && step%60 == 0 {
						if _, err := call("DELETE", "/api/stream/sessions/"+playback.SessionID, nil, viewer.token, 200); err != nil {
							return err
						}
						if err := start(); err != nil {
							return err
						}
					}
					if i == 0 && step == 10 {
						report := PlaybackStateRequest{MediaFileID: file, CurrentTimeSeconds: float64(segment * 2), AttemptID: playback.AttemptID, Paused: true}
						if _, err := call("PUT", "/api/playback/state", report, viewer.token, 200); err != nil {
							return err
						}
						if _, err := call("POST", "/api/admin/activity/stop", map[string]string{"user_id": viewer.id.String(), "media_file_id": file}, f.adminToken, 200); err != nil {
							return err
						}
						stopped, err := call("PUT", "/api/playback/state", report, viewer.token, 200)
						if err != nil {
							return err
						}
						var expired struct {
							Status string `json:"status"`
							Reason string `json:"reason"`
						}
						if err := json.Unmarshal(stopped, &expired); err != nil || expired.Status != "expired" || expired.Reason != "stopped" {
							return fmt.Errorf("paused viewer did not receive the admin stop: %s", stopped)
						}
						if _, err := call("GET", playback.URL, nil, viewer.token, 403); err != nil {
							return err
						}
						if _, err := call("POST", "/api/stream/sessions", streamSessionRequest{MediaFileID: file, Quality: "1080p"}, viewer.token, 403); err != nil {
							return err
						}
						select {
						case <-time.After(stoppedPlaybackGrace + time.Second):
						case <-ctx.Done():
							return ctx.Err()
						}
						if err := start(); err != nil {
							return err
						}
						t.Log("Paused admin stop rejected the old report/token and playback restarted after the stop grace")
					}
					if i == 1 && step == 90 && time.Until(end) > 4*time.Minute {
						for range 12 {
							if _, err := call("PUT", "/api/playback/state", PlaybackStateRequest{MediaFileID: file, CurrentTimeSeconds: float64(segment * 2), AttemptID: playback.AttemptID, Paused: true}, viewer.token, 200); err != nil {
								return err
							}
							select {
							case <-time.After(15 * time.Second):
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						t.Log("Resuming one viewer after a three-minute pause while other viewers continued")
					}
					video := "v0"
					if info.PrimaryVideo().Height >= 720 && step%120 >= 60 {
						video = "v1"
					}
					pair := make(chan error, 2)
					for _, group := range []string{video, fmt.Sprintf("a%d", audio)} {
						go func() {
							data, err := call("GET", fmt.Sprintf("%s%s/seg-%05d.ts%s", prefix, group, segment, query), nil, viewer.token, 200)
							if err == nil && len(data) < 188 {
								err = fmt.Errorf("empty segment for %s", group)
							}
							pair <- err
						}()
					}
					for range 2 {
						if err := <-pair; err != nil {
							return err
						}
					}
					segments.Add(2)
					if _, err := call("PUT", "/api/playback/state", PlaybackStateRequest{MediaFileID: file, CurrentTimeSeconds: float64(segment * 2), AttemptID: playback.AttemptID}, viewer.token, 200); err != nil {
						return err
					}
					if step%15 == 0 {
						vtt, err := call("GET", fmt.Sprintf("%ss0/seg-%d.vtt%s", prefix, segment, query), nil, viewer.token, 200)
						if err != nil {
							return err
						}
						if !bytes.HasPrefix(vtt, []byte("WEBVTT")) || segment == 0 && !bytes.Contains(vtt, []byte("Soak subtitle")) {
							return fmt.Errorf("subtitle output is missing its header or cue")
						}
						data, err := call("GET", "/api/trickplay/"+file+"/manifest"+query, nil, viewer.token, 200)
						if err != nil {
							return err
						}
						var manifest struct {
							Ready       bool   `json:"ready"`
							URLTemplate string `json:"url_template"`
						}
						if err := json.Unmarshal(data, &manifest); err != nil {
							return err
						}
						if manifest.Ready {
							sheet, err := url.Parse(strings.Replace(manifest.URLTemplate, "{index}", "1", 1))
							if err != nil || !strings.HasPrefix(sheet.Path, "/api/trickplay/"+file+"/") {
								return fmt.Errorf("invalid trickplay template %q", manifest.URLTemplate)
							}
							params := sheet.Query()
							params.Set("token", streamToken)
							sheet.RawQuery = params.Encode()
							if _, err := call("GET", sheet.RequestURI(), nil, viewer.token, 200); err != nil {
								return err
							}
						}
					}
					select {
					case <-time.After(2 * time.Second):
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}
			results <- run()
		}()
	}
	go func() {
		run := func() error {
			for n := 5; time.Now().Before(end); n++ {
				path, err := addEpisode(n)
				if err != nil {
					return err
				}
				if err := scan(); err != nil {
					return err
				}
				var file string
				if err := f.db.QueryRowContext(ctx, `SELECT mf.id FROM media_files mf JOIN media m ON m.id=mf.media_id WHERE m.library_id=$1 AND mf.file_path LIKE $2`, library.ID, "%"+filepath.Base(path)).Scan(&file); err != nil {
					return err
				}
				if _, err := call("POST", "/api/downloads/prepare", map[string]any{"media_file_id": file, "max_height": 720}, viewers[0].token, 200, 202); err != nil {
					return err
				}
				if _, err := call("POST", "/api/admin/media/"+mediaID+"/seasons/1/detect-intros", nil, f.adminToken, 202, 409); err != nil {
					return err
				}
				if _, err := call("POST", "/api/admin/jobs/schedules/trickplay_pregen/run", nil, f.adminToken, 200, 202, 409); err != nil {
					return err
				}
				deadline := time.Now().Add(3 * time.Minute)
				completed := false
				for time.Now().Before(deadline) {
					data, err := call("GET", "/api/downloads/status/"+file+"?max_height=720", nil, viewers[0].token, 200)
					if err != nil {
						return err
					}
					var status struct {
						Status string `json:"status"`
					}
					if err := json.Unmarshal(data, &status); err != nil {
						return err
					}
					if status.Status == "failed" {
						return fmt.Errorf("download entered failure backoff")
					}
					var analysed bool
					if err := f.db.QueryRowContext(ctx, `SELECT segments_analysed_at IS NOT NULL FROM media_files WHERE id=$1`, file).Scan(&analysed); err != nil {
						return err
					}
					_, preview := transcode.TrickplayReady(f.server.trickplayBaseDir(), file, path)
					if status.Status == "ready" && analysed && preview {
						completed = true
						break
					}
					time.Sleep(time.Second)
				}
				if !completed {
					return fmt.Errorf("background round %d did not finish within three minutes", n-4)
				}
				rounds.Add(1)
				select {
				case <-time.After(min(time.Minute, time.Until(end))):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		results <- run()
	}()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for done := 0; done < 5; {
		select {
		case err := <-results:
			done++
			if err != nil {
				t.Error(err)
				cancel()
			}
		case <-ticker.C:
			var memory runtime.MemStats
			runtime.ReadMemStats(&memory)
			t.Logf("Workload progress: segments=%d sessions=%d background_rounds=%d heap_mib=%d goroutines=%d", segments.Load(), starts.Load(), rounds.Load(), memory.HeapAlloc>>20, runtime.NumGoroutine())
		}
	}
	if rounds.Load() == 0 || segments.Load() == 0 {
		t.Error("workload did not exercise all job classes")
	}
	if database.SQLDialect().Name() == "sqlite" {
		var integrity string
		if err := f.db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
			t.Errorf("integrity=%s error=%v", integrity, err)
		}
	}
	if !t.Failed() {
		t.Logf("Completed %s workload: segments=%d sessions=%d background_rounds=%d", duration, segments.Load(), starts.Load(), rounds.Load())
	}
}
