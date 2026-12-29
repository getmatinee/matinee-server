// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for who starts seek-preview generation and when the background sweep steps aside for playback

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const fakeTrickplayFFmpeg = `#!/bin/sh
number=1
frames=6
while [ "$#" -gt 0 ]; do
  case "$1" in
    -start_number) number=$2; shift 2;;
    -frames:v) frames=$2; shift 2;;
    -i|-ss|-t) shift 2;;
    *) output=$1; shift;;
  esac
done
end=$((number + frames))
while [ "$number" -lt "$end" ]; do /bin/cp "$TRICKPLAY_TEST_PNG" "$(printf "$output" "$number")"; number=$((number + 1)); done
`

// Admins watching the insights page must not spend the slots, or merely looking at who plays would queue decodes
func TestOnlyAViewersPollStartsTrickplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	f := newAuthzFixture(t)
	root := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("..", "transcode", "testdata", "trickplay.png"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRICKPLAY_TEST_PNG", fixture)
	f.server.transcodingSettings.set(models.TranscodingSettings{SegmentDuration: 4, TrickplayInterval: 10})
	f.server.config.MediaPath = root
	f.server.config.MetadataCachePath = filepath.Join(root, "metadata")
	f.server.background, f.server.backgroundCancel = context.WithCancel(t.Context())
	t.Cleanup(f.server.backgroundCancel)
	// The live transcoder admits background renders, and an earlier test may have shut its own down
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir()})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	bin := filepath.Join(root, "ffmpeg")
	if err := os.WriteFile(bin, []byte(fakeTrickplayFFmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)

	library := f.seedLibrary(t, true)
	seed := func() string {
		fileID := f.seedFile(t, f.seedMedia(t, library, "movie"), 1)
		f.exec(`UPDATE media_files SET duration_seconds = 120, video_codec = 'h264' WHERE id = $1`, fileID)
		var relative string
		if err := f.db.QueryRow(`SELECT file_path FROM media_files WHERE id = $1`, fileID).Scan(&relative); err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("source"), 0o644); err != nil {
			t.Fatal(err)
		}
		return fileID.String()
	}
	poll := func(fileID, token string) {
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/trickplay/"+fileID+"/manifest?token="+token, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("manifest answered %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	readyWithin := func(fileID string, wait time.Duration) bool {
		deadline := time.Now().Add(wait)
		for {
			if _, ok := transcode.TrickplayReady(f.server.trickplayBaseDir(), fileID, ""); ok {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	watched := seed()
	token, err := f.server.signStreamToken(streamTokenClaims{FileID: watched, UserID: f.viewer.String(), AuthSessionID: liveAuthSession(t, f.db, f.viewer)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	poll(watched, token)
	if !readyWithin(watched, 10*time.Second) {
		t.Fatal("a viewer polling a missing set did not start its generation")
	}

	observed := seed()
	poll(observed, f.assetToken(t, f.adminToken))
	if readyWithin(observed, time.Second) {
		t.Error("an admin looking at the insights page started a generation")
	}
}

// Every pregen file is a full decode, so the sweep holds while a video heartbeat is fresh
func TestPregenWaitsWhileAnybodyPlays(t *testing.T) {
	cases := []struct {
		name       string
		mediaType  string
		age        time.Duration
		unreadable bool
		pauseOff   bool
		sameFile   bool
		want       error
	}{
		{"a fresh video heartbeat holds the sweep", "movie", 0, false, false, false, context.DeadlineExceeded},
		{"a heartbeat older than the active window lets it run", "movie", 2 * time.Minute, false, false, false, nil},
		{"somebody listening to music does not hold it", "music", 0, false, false, false, nil},
		{"a playback that cannot be read holds it", "movie", 2 * time.Minute, true, false, false, context.DeadlineExceeded},
		{"with the pause setting off a fresh heartbeat does not hold it", "movie", 0, false, true, false, nil},
		{"the file being watched goes to its viewer", "movie", 0, false, false, true, transcode.ErrTrickplayPreempted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newPregenFixture(t)
			library := f.seedLibrary(t, true)
			playing := f.seedFile(t, f.seedMedia(t, library, tc.mediaType), 1)
			held := f.seedFile(t, f.seedMedia(t, library, "movie"), 2)
			if tc.sameFile {
				held = playing
			}
			f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at)
				VALUES ($1, $2, 60, FALSE, $3, $3)`, f.viewer, playing, time.Now().UTC().Add(-tc.age))
			if tc.unreadable {
				f.exec(`DROP TABLE playback_state`)
			}
			if tc.pauseOff {
				pause := false
				if err := f.server.persistJobsSettings(models.JobsSettings{TrickplayPregenPauseForPlayback: &pause}); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			err := f.server.holdForPlayback(ctx, held, &pregenPlayback{read: f.server.activeVideoFiles})
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Errorf("hold ended with %v, want %v", err, tc.want)
			}
			if holding := trickplayPregenHolding.Load(); holding != 0 {
				t.Errorf("a finished hold left %d holders counted", holding)
			}
		})
	}
}

// Saved flags must work on both backends, since SQLite reads a JSON true as the integer 1
func TestTrickplayFollowsTheLibraryFlag(t *testing.T) {
	cases := []struct {
		name        string
		libraryType string
		advanced    string
		want        bool
	}{
		{"a movie library without a saved flag previews", "movie", `{}`, true},
		{"a tv library without a saved flag previews", "tv", `{}`, true},
		{"a movie library saved with the flag on previews", "movie", `{"trickplay_enabled": true}`, true},
		{"a tv library saved with the flag on previews", "tv", `{"show_in_continue": true, "trickplay_enabled": true}`, true},
		{"a tv library saved with the flag off does not", "tv", `{"trickplay_enabled": false}`, false},
		{"a music library does not preview", "music", `{}`, false},
		{"an audio library never previews, as its settings offer no switch", "audiobooks", `{"trickplay_enabled": true}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			library := f.seedLibrary(t, true)
			f.exec(`UPDATE libraries SET library_type = $1, advanced_settings = $2 WHERE id = $3`, tc.libraryType, tc.advanced, library)
			fileID := f.seedFile(t, f.seedMedia(t, library, "movie"), 1)

			if got := f.server.trickplayEnabledForFile(fileID); got != tc.want {
				t.Errorf("enabled for the file = %t, want %t", got, tc.want)
			}
			ids, err := f.server.trickplayLibraries()
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, id := range ids {
				listed = listed || id == library
			}
			if listed != tc.want {
				t.Errorf("listed for the sweep = %t, want %t", listed, tc.want)
			}
		})
	}
}

// Sweeps starting again after a restart show the sets that already exist rather than counting from zero
func TestPregenProgressCountsExistingSets(t *testing.T) {
	f, root := newPregenFixture(t)
	// Without an ffmpeg binary the missing file fails at once, which is all the count needs
	t.Setenv("PATH", t.TempDir())
	library := f.seedLibrary(t, true)
	var files []uuid.UUID
	for part := 1; part <= 3; part++ {
		files = append(files, seedPregenVideo(t, f, root, library, part))
	}
	for _, fileID := range files[:2] {
		writeTrickplaySet(t, f.server.trickplayBaseDir(), fileID)
	}

	f.server.sweepTrickplayPregen(true)

	got := fmt.Sprintf("%d of %d", trickplayPregenDone.Load(), trickplayPregenTotal.Load())
	if got != "3 of 3" {
		t.Errorf("progress = %s, want 3 of 3", got)
	}
	if trickplayPregenGenerated.Load() != 0 {
		t.Errorf("generated = %d without a working ffmpeg", trickplayPregenGenerated.Load())
	}
	if _, ok := transcode.TrickplayReady(f.server.trickplayBaseDir(), files[2].String(), ""); ok {
		t.Error("the file without previews reads as ready")
	}
}

// Logs each batch as file name and start number, and waits while a file named after it exists under TRICKPLAY_TEST_GATES
const gatedTrickplayFFmpeg = `#!/bin/sh
number=1
frames=6
while [ "$#" -gt 0 ]; do
  case "$1" in
    -start_number) number=$2; shift 2;;
    -frames:v) frames=$2; shift 2;;
    -i) input=$2; shift 2;;
    -ss|-t) shift 2;;
    *) output=$1; shift;;
  esac
done
name=$(basename "$input" .mkv)
printf '%s %s\n' "$name" "$number" >> "$TRICKPLAY_TEST_LOG"
tries=0
while [ -e "$TRICKPLAY_TEST_GATES/$name-$number" ] && [ "$tries" -lt 1000 ]; do sleep 0.01; tries=$((tries + 1)); done
end=$((number + frames))
while [ "$number" -lt "$end" ]; do /bin/cp "$TRICKPLAY_TEST_PNG" "$(printf "$output" "$number")"; number=$((number + 1)); done
`

func newPregenFixture(t *testing.T) (*authzFixture, string) {
	t.Helper()
	f := newAuthzFixture(t)
	root := t.TempDir()
	fixture, err := filepath.Abs(filepath.Join("..", "transcode", "testdata", "trickplay.png"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRICKPLAY_TEST_PNG", fixture)
	f.server.transcodingSettings.set(models.TranscodingSettings{SegmentDuration: 4, TrickplayInterval: 10})
	f.server.config.MediaPath = root
	f.server.config.MetadataCachePath = filepath.Join(root, "metadata")
	f.server.background, f.server.backgroundCancel = context.WithCancel(t.Context())
	t.Cleanup(f.server.backgroundCancel)
	previous := pregenIdlePoll
	pregenIdlePoll = 10 * time.Millisecond
	t.Cleanup(func() { pregenIdlePoll = previous })
	return f, root
}

// Seeds a three-minute video whose source file exists under the media root
func seedPregenVideo(t *testing.T, f *authzFixture, root string, library uuid.UUID, part int) uuid.UUID {
	t.Helper()
	fileID := f.seedFile(t, f.seedMedia(t, library, "movie"), part)
	relative := fmt.Sprintf("movies/video-%d.mkv", part)
	f.exec(`UPDATE media_files SET video_codec = 'h264', duration_seconds = 180, file_path = $1 WHERE id = $2`, relative, fileID)
	full := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	return fileID
}

// The manifest names the source seedPregenVideo wrote, since a set only counts as ready for the file it was made from
func writeTrickplaySet(t *testing.T, baseDir string, fileID uuid.UUID) {
	t.Helper()
	dir := transcode.TrickplayDir(baseDir, fileID.String())
	m := transcode.TrickplayManifest{Interval: 10, Count: 1, Width: 320, Height: 180, Columns: 5, Rows: 5, Published: 1, SourceSize: 1, SourceMTimeNano: 1}
	sources, _ := filepath.Glob(filepath.Join(filepath.Dir(baseDir), "movies", "video-*.mkv"))
	if len(sources) == 1 {
		if info, err := os.Stat(sources[0]); err == nil {
			m.SourceSize, m.SourceMTimeNano = info.Size(), info.ModTime().UnixNano()
		}
	}
	manifest, _ := json.Marshal(m)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Installs the gated ffmpeg and returns its batch log and the directory whose files hold batches
func installGatedFFmpeg(t *testing.T) (log, gates string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(gatedTrickplayFFmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	log = filepath.Join(bin, "batches")
	gates = t.TempDir()
	t.Setenv("TRICKPLAY_TEST_LOG", log)
	t.Setenv("TRICKPLAY_TEST_GATES", gates)
	return log, gates
}

func gate(t *testing.T, gates, name string) func() {
	t.Helper()
	path := filepath.Join(gates, name)
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(path) }
}

func batchLog(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPregenRunsFilesInParallelUpToTheSetting(t *testing.T) {
	f, root := newPregenFixture(t)
	log, gates := installGatedFFmpeg(t)
	if err := f.server.persistJobsSettings(models.JobsSettings{TrickplayPregenWorkers: 3}); err != nil {
		t.Fatal(err)
	}
	library := f.seedLibrary(t, true)
	var opens []func()
	for part := 1; part <= 5; part++ {
		seedPregenVideo(t, f, root, library, part)
		opens = append(opens, gate(t, gates, fmt.Sprintf("video-%d-1", part)))
	}

	done := make(chan struct{})
	go func() {
		f.server.sweepTrickplayPregen(true)
		close(done)
	}()
	started := func() int { return strings.Count(batchLog(log), " 1\n") }
	eventually(t, "three files to start", func() bool { return started() == 3 })
	time.Sleep(200 * time.Millisecond)
	if n := started(); n != 3 {
		t.Fatalf("%d files started with three parallel files allowed", n)
	}
	for _, open := range opens {
		open()
	}
	<-done
	if generated := trickplayPregenGenerated.Load(); generated != 5 {
		t.Errorf("generated %d of 5 files", generated)
	}
}

// Fails every file with the message in TRICKPLAY_TEST_ERROR and logs each try
const failingTrickplayFFmpeg = `#!/bin/sh
echo try >> "$TRICKPLAY_TEST_LOG"
echo "$TRICKPLAY_TEST_ERROR" >&2
exit 1
`

func TestPregenLeavesAnUnreadableFileAloneUntilItChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	f, root := newPregenFixture(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(failingTrickplayFFmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "tries")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TRICKPLAY_TEST_LOG", log)
	video := seedPregenVideo(t, f, root, f.seedLibrary(t, true), 1)
	source := filepath.Join(root, "movies", "video-1.mkv")
	// Every night starts without the day-long marker a failed run leaves behind
	night := func(fault string) int {
		t.Setenv("TRICKPLAY_TEST_ERROR", fault)
		if err := os.RemoveAll(transcode.TrickplayDir(f.server.trickplayBaseDir(), video.String())); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(log)
		f.server.sweepTrickplayPregen(false)
		if got := fmt.Sprintf("%d of %d", trickplayPregenDone.Load(), trickplayPregenTotal.Load()); got != "1 of 1" {
			t.Errorf("progress = %s, want 1 of 1", got)
		}
		return strings.Count(batchLog(log), "try")
	}
	if err := f.server.persistJobsSettings(models.JobsSettings{TrickplayPregenEnabled: true}); err != nil {
		t.Fatal(err)
	}

	for _, fault := range []string{"No space left on device", "video-1.mkv: Permission denied"} {
		if tries := night(fault) + night(fault); tries != 2 {
			t.Errorf("%q was tried %d times in two nights, want each night", fault, tries)
		}
	}
	const unreadable = "video-1.mkv: Invalid data found when processing input"
	if tries := night(unreadable); tries != 1 {
		t.Fatalf("the first night tried %d times", tries)
	}
	if tries := night(unreadable) + night(unreadable); tries != 0 {
		t.Errorf("an unchanged file was tried %d more times", tries)
	}
	if err := os.Rename(source, source+".away"); err != nil {
		t.Fatal(err)
	}
	f.server.sweepTrickplayPregen(false)
	if err := os.Rename(source+".away", source); err != nil {
		t.Fatal(err)
	}
	if tries := night(unreadable); tries != 0 {
		t.Errorf("a file whose drive was away for a night was tried %d more times", tries)
	}
	if err := os.WriteFile(source, []byte("a better copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if first, second := night(unreadable), night(unreadable); first != 1 || second != 0 {
		t.Errorf("a changed file was tried %d and then %d times, want one new try", first, second)
	}
}

func TestOnlyAFaultOfTheFileIsRemembered(t *testing.T) {
	exited := exec.Command("sh", "-c", "exit 1").Run()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"a decoder that rejects the data", ffmpegrun.WaitError("ffmpeg", exited, "moov atom not found"), true},
		{"no picture in the whole file", errors.New("trickplay produced no thumbnails"), true},
		{"a full helper queue", fmt.Errorf("batch: %w", ffmpegrun.ErrBusy), false},
		{"a cancelled run", fmt.Errorf("ffmpeg stopped: %w", context.Canceled), false},
		{"a batch that ran out of time", fmt.Errorf("ffmpeg stopped: %w", context.DeadlineExceeded), false},
		{"a server that shuts down", transcode.ErrManagerClosed, false},
		{"no ffmpeg on the path", fmt.Errorf("ffmpeg failed to start: %w", &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound}), false},
		{"a full disk under the sheets", &os.PathError{Op: "write", Path: "00001.jpg", Err: syscall.ENOSPC}, false},
		{"a cache folder without write access", &os.PathError{Op: "mkdir", Path: "trickplay", Err: syscall.EACCES}, false},
		{"a kill from outside", ffmpegrun.WaitError("ffmpeg", errors.New("signal: killed"), ""), false},
		{"a mount that drops", ffmpegrun.WaitError("ffmpeg", exited, "film.mkv: Input/output error"), false},
	} {
		if got := pregenFailureStays(tc.err); got != tc.want {
			t.Errorf("%s: remembered = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Players poll for as long as a film runs, and a file without previews would log the same line each time
func TestARefusedTrickplayPollIsLoggedOnce(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	f.server.debug.Store(true)
	previous := log.Writer()
	t.Cleanup(func() { log.SetOutput(previous) })
	var lines bytes.Buffer
	log.SetOutput(&lines)
	for part := 1; part <= 2; part++ {
		id := seedPregenVideo(t, f, root, library, part)
		f.exec(`UPDATE media_files SET duration_seconds = 0 WHERE id = $1`, id)
		for range 5 {
			f.server.armTrickplayFromPoll(id, filepath.Join(root, "movies", fmt.Sprintf("video-%d.mkv", part)))
		}
	}
	log.SetOutput(previous)
	if got := strings.Count(lines.String(), "not started"); got != 2 {
		t.Errorf("ten polls of two files logged %d lines, want one per file:\n%s", got, lines.String())
	}
}

// Pausing only between files would let a started film run through a whole evening of streams
func TestPregenHoldsMidFileWhileAVideoPlays(t *testing.T) {
	f, root := newPregenFixture(t)
	log, gates := installGatedFFmpeg(t)
	library := f.seedLibrary(t, true)
	sweeping := seedPregenVideo(t, f, root, library, 1)
	watched := f.seedFile(t, f.seedMedia(t, library, "movie"), 9)
	openFirstBatch := gate(t, gates, "video-1-1")

	done := make(chan struct{})
	go func() {
		f.server.sweepTrickplayPregen(true)
		close(done)
	}()
	eventually(t, "the first batch", func() bool { return batchLog(log) == "video-1 1\n" })
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at)
		VALUES ($1, $2, 60, FALSE, $3, $3)`, f.viewer, watched, time.Now().UTC())
	openFirstBatch()
	eventually(t, "the sweep to hold", func() bool { return trickplayPregenHolding.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := batchLog(log); got != "video-1 1\n" {
		t.Fatalf("batches decoded while a video played: %q", got)
	}

	f.exec(`DELETE FROM playback_state WHERE media_file_id = $1`, watched)
	<-done
	if got := batchLog(log); got != "video-1 1\nvideo-1 7\nvideo-1 13\n" {
		t.Errorf("a resumed file repeated or skipped a batch: %q", got)
	}
	if manifest, ready := transcode.TrickplayReady(f.server.trickplayBaseDir(), sweeping.String(), ""); !ready || manifest.Count != 18 {
		t.Errorf("published %+v ready=%t, want 18 tiles", manifest, ready)
	}
}

// Otherwise a held run keeps the claim on the watched file, so the viewer's own previews could never start
func TestPregenHandsAPlayedFileToItsViewer(t *testing.T) {
	f, root := newPregenFixture(t)
	log, gates := installGatedFFmpeg(t)
	library := f.seedLibrary(t, true)
	watched := seedPregenVideo(t, f, root, library, 1)
	openFirstBatch := gate(t, gates, "video-1-1")

	done := make(chan struct{})
	go func() {
		f.server.sweepTrickplayPregen(true)
		close(done)
	}()
	eventually(t, "the first batch", func() bool { return batchLog(log) == "video-1 1\n" })
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at, updated_at)
		VALUES ($1, $2, 60, FALSE, $3, $3)`, f.viewer, watched, time.Now().UTC())
	openFirstBatch()
	baseDir := f.server.trickplayBaseDir()
	eventually(t, "the sweep to give the file up", func() bool {
		_, err := os.Stat(filepath.Join(transcode.TrickplayDir(baseDir, watched.String()), "00001.webp"))
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(filepath.Join(transcode.TrickplayDir(baseDir, watched.String()), "failed")); err == nil {
		t.Error("handing the file to its viewer earned the failure back-off")
	}
	if done := trickplayPregenDone.Load(); done != 0 {
		t.Errorf("a handed over file counted as done: %d", done)
	}

	f.exec(`DELETE FROM playback_state WHERE media_file_id = $1`, watched)
	<-done
	if _, ready := transcode.TrickplayReady(baseDir, watched.String(), ""); !ready {
		t.Error("the sweep did not come back for the file once its viewer stopped")
	}
}

func TestPregenPriorityPicksTheWorkClass(t *testing.T) {
	for priority, want := range map[string]ffmpegrun.WorkClass{
		pregenPriorityLow:    ffmpegrun.Preview,
		pregenPriorityNormal: ffmpegrun.PreviewNormal,
	} {
		if got := pregenWorkClass(priority); got != want {
			t.Errorf("priority %q runs as class %d, want %d", priority, got, want)
		}
	}
}

// Switching a library off is a promise that its previews go, and a set left behind would still be served
func TestSwitchingTrickplayOffRemovesTheLibrarysSets(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	baseDir := f.server.trickplayBaseDir()
	writeTrickplaySet(t, baseDir, fileID)
	patch := func(advanced string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":"authz-scratch","library_type":"movie","advanced_settings":%s}`, advanced)
		if recorder := f.do(t, http.MethodPatch, "/api/libraries/"+library.String(), body, f.adminToken, false); recorder.Code != http.StatusOK {
			t.Fatalf("library update answered %d: %s", recorder.Code, recorder.Body.String())
		}
	}

	patch(`{"trickplay_enabled": true}`)
	time.Sleep(50 * time.Millisecond)
	if _, ready := transcode.TrickplayReady(baseDir, fileID.String(), ""); !ready {
		t.Fatal("saving a library that stays on removed its previews")
	}
	patch(`{"trickplay_enabled": false}`)
	eventually(t, "the switched-off library's set to go", func() bool {
		_, err := os.Stat(transcode.TrickplayDir(baseDir, fileID.String()))
		return os.IsNotExist(err)
	})
}

func TestADisabledLibraryServesNoPreviews(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	writeTrickplaySet(t, f.server.trickplayBaseDir(), fileID)
	token, err := f.server.signStreamToken(streamTokenClaims{FileID: fileID.String(), UserID: f.viewer.String(), AuthSessionID: liveAuthSession(t, f.db, f.viewer)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	manifest := func() int {
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/trickplay/"+fileID.String()+"/manifest?token="+token, nil))
		return recorder.Code
	}

	if code := manifest(); code != http.StatusOK {
		t.Fatalf("an enabled library answered %d", code)
	}
	f.exec(`UPDATE libraries SET advanced_settings = $1 WHERE id = $2`, `{"trickplay_enabled": false}`, library)
	if code := manifest(); code != http.StatusNotFound {
		t.Errorf("a switched-off library answered %d, want 404 so the player stops asking", code)
	}
}

func TestDeletingALibraryRemovesItsArtifacts(t *testing.T) {
	f, root := newPregenFixture(t)
	library := f.seedLibrary(t, true)
	fileID := seedPregenVideo(t, f, root, library, 1)
	baseDir := f.server.trickplayBaseDir()
	writeTrickplaySet(t, baseDir, fileID)
	download := filepath.Join(transcode.DownloadDir(f.server.downloadBaseDir()), fileID.String()+"-original.mp4")
	if err := os.MkdirAll(filepath.Dir(download), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(download, []byte("render"), 0o644); err != nil {
		t.Fatal(err)
	}

	if recorder := f.do(t, http.MethodDelete, "/api/libraries/"+library.String(), "", f.adminToken, false); recorder.Code != http.StatusOK {
		t.Fatalf("library delete answered %d: %s", recorder.Code, recorder.Body.String())
	}
	eventually(t, "the deleted library's artifacts to go", func() bool {
		_, set := os.Stat(transcode.TrickplayDir(baseDir, fileID.String()))
		_, render := os.Stat(download)
		return os.IsNotExist(set) && os.IsNotExist(render)
	})
}

func TestLoweringTheTrickplayCapPrunesAtOnce(t *testing.T) {
	f, root := newPregenFixture(t)
	f.server.transcoder = transcode.NewManager(transcode.ManagerConfig{CacheDir: t.TempDir()})
	t.Cleanup(func() { f.server.transcoder.Shutdown(context.Background()) })
	library := f.seedLibrary(t, true)
	baseDir := f.server.trickplayBaseDir()
	var files []uuid.UUID
	for part := 1; part <= 2; part++ {
		fileID := seedPregenVideo(t, f, root, library, part)
		writeTrickplaySet(t, baseDir, fileID)
		f.exec(`INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, $2, $3)`,
			fileID, int64(400<<20), time.Now().UTC().Add(time.Duration(part-3)*time.Hour))
		files = append(files, fileID)
	}

	settings := defaultTranscodingSettings()
	settings.TrickplayCacheMaxGB = 0.5
	body, _ := json.Marshal(settings)
	if recorder := f.do(t, http.MethodPut, "/api/settings/transcoding", string(body), f.adminToken, false); recorder.Code != http.StatusOK {
		t.Fatalf("settings save answered %d: %s", recorder.Code, recorder.Body.String())
	}
	eventually(t, "the cache to shrink under the lowered cap", func() bool {
		size, err := f.server.trickplayCacheBytes(t.Context())
		return err == nil && size <= 512<<20
	})
	if _, err := os.Stat(transcode.TrickplayDir(baseDir, files[0].String())); !os.IsNotExist(err) {
		t.Errorf("the older set is still on disk: %v", err)
	}
	if _, err := os.Stat(transcode.TrickplayDir(baseDir, files[1].String())); err != nil {
		t.Errorf("the newer set went too: %v", err)
	}
}
