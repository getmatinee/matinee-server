// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests a library a plugin fills from another server, from its scan to playback, access rights and removal

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

type pluginLibraryFixture struct {
	*authzFixture
	t       *testing.T
	video   []byte
	library uuid.UUID
	media   uuid.UUID
	file    uuid.UUID
}

func encodedVideo(t *testing.T) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	path := filepath.Join(t.TempDir(), "video.mp4")
	if out, err := exec.Command(ffmpeg, "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-movflags", "+faststart", path).CombinedOutput(); err != nil {
		t.Skipf("could not encode the test video: %v %s", err, out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func newPluginLibraryFixture(t *testing.T) *pluginLibraryFixture {
	t.Helper()
	f := &pluginLibraryFixture{authzFixture: newAuthzFixture(t), t: t, video: encodedVideo(t)}
	tube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token right" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "video.mp4", time.Unix(1700000000, 0), bytes.NewReader(f.video))
	}))
	t.Cleanup(tube.Close)

	s, dir := f.server, t.TempDir()
	s.config.MediaPath, s.config.MetadataCachePath, s.config.PluginsPath = t.TempDir(), filepath.Join(dir, "metadata"), filepath.Join(dir, "plugins")
	s.background = context.Background()
	script := fmt.Sprintf(`
		matinee.libraries.open({ key: 'home', name: 'Videos', baseUrl: %q, headers: { Authorization: 'Token right' } });
		matinee.libraries.onSync(function (run) {
			matinee.libraries.put(run.key, { series: { id: 'channel', title: 'A channel' }, episodes: [
				{ id: 'aaa', season: 2024, title: 'First', date: '2024-02-01', version: 1700000000, duration: 4, url: '/media/aaa.mp4', size: %d, videoCodec: 'h264', width: 320, height: 180, audio: [{ index: 1, codec: 'aac' }] }] });
			return { done: true };
		});`, tube.URL, len(f.video))
	manifest := `{"id":"tube","name":"Tube","version":"1.0.0","main":"main.js","scopes":["libraries"]}`
	if err := os.MkdirAll(filepath.Join(s.config.PluginsPath, "tube"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"main.js": script, "manifest.json": manifest} {
		if err := os.WriteFile(filepath.Join(s.config.PluginsPath, "tube", name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`INSERT INTO plugins (plugin_id, name, version, manifest) VALUES ('tube', 'Tube', '1.0.0', $1)`, manifest)

	remotemedia.Configure(filepath.Join(s.config.MetadataCachePath, "remote"))
	deps := s.scannerDeps()
	deps.BroadcastJobByID, deps.NotifySchedules = func(uuid.UUID) {}, func() {}
	s.jobs = scanner.New(deps)
	s.plugins = plugins.NewManager(plugins.Deps{DB: f.db, Dir: s.config.PluginsPath, Secret: s.config.JWTSecret, Libraries: s.jobs, RemoveLibrary: s.removeLibrary, MediaFolder: s.pluginMediaFolder})
	s.plugins.LoadInstalled()
	s.jobs.Start()
	t.Cleanup(func() {
		s.jobs.Stop()
		_ = s.plugins.Shutdown(context.Background())
		_ = s.backgroundWork.CloseAndWait(context.Background())
		remotemedia.Configure("")
	})
	if err := f.db.QueryRow(`SELECT id FROM libraries WHERE plugin_id = 'tube'`).Scan(&f.library); err != nil {
		t.Fatalf("the plugin opened no library: %v, status %+v", err, s.plugins.StatusFor("tube"))
	}
	f.scan()
	if err := f.db.QueryRow(`SELECT mf.media_id, mf.id FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE m.library_id = $1`, f.library).Scan(&f.media, &f.file); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *pluginLibraryFixture) scan() {
	f.t.Helper()
	if got := f.do(f.t, http.MethodPost, "/api/libraries/"+f.library.String()+"/scan", "", f.adminToken, false); got.Code >= 300 {
		f.t.Fatalf("the scan answered %d %s", got.Code, got.Body)
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var status, log string
		if err := f.db.QueryRow(`SELECT status, COALESCE(logs, '') FROM library_jobs WHERE library_id = $1 ORDER BY created_at DESC LIMIT 1`, f.library).Scan(&status, &log); err != nil {
			f.t.Fatal(err)
		}
		switch status {
		case "completed":
			return
		case "failed", "cancelled":
			f.t.Fatalf("the scan ended as %s: %s", status, log)
		}
	}
	f.t.Fatal("the scan did not end")
}

func (f *pluginLibraryFixture) expect(status int, method, path, body, token string) *httptest.ResponseRecorder {
	f.t.Helper()
	got := f.do(f.t, method, path, body, token, false)
	if got.Code != status {
		f.t.Errorf("%s %s answered %d, want %d: %s", method, path, got.Code, status, got.Body)
	}
	return got
}

func TestAVideoOfAnotherServerPlaysForUsersWithAccess(t *testing.T) {
	f := newPluginLibraryFixture(t)
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir()})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	request := fmt.Sprintf(`{"media_file_id":%q,"quality":"original","video_codecs":["h264"],"audio_codecs":["aac"],"containers":["mp4"]}`, f.file)
	f.expect(http.StatusNotFound, http.MethodPost, "/api/stream/sessions", request, f.viewerToken)
	f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, f.library, f.viewer)
	answer := f.expect(http.StatusOK, http.MethodPost, "/api/stream/sessions", request, f.viewerToken)
	var session struct {
		URL    string `json:"url"`
		Format string `json:"format"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &session); err != nil || session.Format != "mp4" {
		t.Fatalf("session %s, err %v, want direct play", answer.Body, err)
	}
	req := httptest.NewRequest(http.MethodGet, session.URL, nil)
	req.Header.Set("Range", "bytes=1000-1999")
	got := httptest.NewRecorder()
	f.server.router.ServeHTTP(got, req)
	if got.Code != http.StatusPartialContent || !bytes.Equal(got.Body.Bytes(), f.video[1000:2000]) {
		t.Errorf("the range answered %d with %d bytes", got.Code, got.Body.Len())
	}
	if want := fmt.Sprintf("bytes 1000-1999/%d", len(f.video)); got.Header().Get("Content-Range") != want {
		t.Errorf("Content-Range = %q, want %q", got.Header().Get("Content-Range"), want)
	}
}

func TestAnAdminCannotTurnAPluginLibraryIntoSomethingElse(t *testing.T) {
	f := newPluginLibraryFixture(t)
	library, media := "/api/libraries/"+f.library.String(), "/api/admin/media/"+f.media.String()
	f.expect(http.StatusOK, http.MethodPatch, library, `{"name":"Mine","library_type":"tv","language":"de-DE","paths":["/"],"metadata_settings":{"lookups_enabled":true},"advanced_settings":{"show_in_continue":false}}`, f.adminToken)
	stored, err := f.server.loadLibrary(f.library)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != "Videos" || len(stored.Paths) != 0 || scanner.LibraryMetadataLookupsEnabled(stored) || stored.Language != "de-DE" {
		t.Errorf("the library became %+v", stored)
	}
	f.expect(http.StatusConflict, http.MethodPost, media+"/identify", `{"provider":"tmdb","external_id":"1"}`, f.adminToken)
	f.expect(http.StatusNotFound, http.MethodPost, media+"/seasons/2024/detect-intros", "", f.adminToken)
	if got := f.expect(http.StatusOK, http.MethodGet, media+"/intro-status", "", f.adminToken); strings.Contains(got.Body.String(), "season_number") {
		t.Errorf("intro detection lists %s", got.Body)
	}
	if got := f.expect(http.StatusOK, http.MethodGet, "/api/admin/metadata/review?conflicts=true", "", f.adminToken); strings.Contains(got.Body.String(), f.media.String()) {
		t.Errorf("the channel is up for review: %s", got.Body)
	}
	if got := f.expect(http.StatusOK, http.MethodGet, media+"/metadata", "", f.adminToken); !strings.Contains(got.Body.String(), `"from_plugin":true`) {
		t.Error("the editor is not told that a plugin fills the title")
	}
}

func TestAPluginLibraryIsDeletedOnlyOnceThePluginLetsGo(t *testing.T) {
	f := newPluginLibraryFixture(t)
	path := "/api/libraries/" + f.library.String()
	folder := filepath.Join(remotemedia.Root(), f.library.String())
	f.expect(http.StatusConflict, http.MethodDelete, path, "", f.adminToken)
	if got := f.expect(http.StatusOK, http.MethodGet, "/api/libraries", "", f.adminToken); !strings.Contains(got.Body.String(), `"plugin_active":true`) {
		t.Errorf("the list hides that the plugin holds the library: %s", got.Body)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatal(err)
	}
	_ = f.server.plugins.Unload("tube")
	f.expect(http.StatusOK, http.MethodDelete, path, "", f.adminToken)
	if !f.server.backgroundWork.CloseAndWait(context.Background()) {
		t.Fatal("the removal did not end")
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the pointers stayed behind, err %v", err)
	}
}

func TestAPluginReadsNoFolderOutsideOfTheMediaFolder(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MediaPath = t.TempDir()
	inside := filepath.Join(f.server.config.MediaPath, "tube")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"tube", "/tube", inside} {
		if full, found, err := f.server.pluginMediaFolder(folder); err != nil || !found || full != inside {
			t.Errorf("%s is %q, found %v, err %v", folder, full, found, err)
		}
	}
	if _, found, err := f.server.pluginMediaFolder("gone"); err != nil || found {
		t.Errorf("a missing folder is found %v, err %v", found, err)
	}
	for _, folder := range []string{"../", "/etc", inside + "/../../"} {
		if full, _, err := f.server.pluginMediaFolder(folder); err == nil && !mediapath.Within(f.server.config.MediaPath, full) {
			t.Errorf("%s was accepted as %s", folder, full)
		}
	}
}
