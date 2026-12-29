// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Replaced movie files must refresh their playable tracks and retry failed probes

package scanner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
)

func TestMovieScanReprobesChangedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell ffprobe fixture")
	}
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET file_size = 99, mtime = 1, duration_seconds = 10 WHERE media_id = $1`, film); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	probe := filepath.Join(bin, "ffprobe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	quiet := jobLogger(func(string, string) {})
	if err := r.scanGenericLibrary(context.Background(), library, quiet, nil); err != nil {
		t.Fatal(err)
	}
	var size, duration int
	if err := r.deps.DB.QueryRow(`SELECT file_size FROM media_files WHERE media_id = $1`, film).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size != 99 {
		t.Error("a failed probe marked the changed file as processed")
	}
	output := `#!/bin/sh
printf '%s' '{"format":{"duration":"240","format_name":"matroska"},"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":1920,"height":1080},{"index":1,"codec_type":"audio","codec_name":"aac"}]}'
`
	if err := os.WriteFile(probe, []byte(output), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.scanGenericLibrary(context.Background(), library, quiet, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.deps.DB.QueryRow(`SELECT duration_seconds FROM media_files WHERE media_id = $1`, film).Scan(&duration); err != nil {
		t.Fatal(err)
	}
	if duration != 240 {
		t.Errorf("duration = %d, want 240 from the replacement file", duration)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_audio_tracks WHERE media_file_id IN (SELECT id FROM media_files WHERE media_id = $1)`, film); n != 1 {
		t.Errorf("audio tracks = %d, want 1", n)
	}
}

func TestMovieProbeWithoutDurationIsSkippedOnlyAfterSuccessfulStorage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell ffprobe fixture")
	}
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	touch(t, root, "movies/Film.mkv")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET file_size = 99, mtime = 1, duration_seconds = 10 WHERE media_id = $1`, film); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nprintf '%s' '{\"format\":{\"format_name\":\"matroska\"},\"streams\":[{\"index\":0,\"codec_type\":\"video\",\"codec_name\":\"h264\"}]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logger := jobLogger(func(_, message string) { logs = append(logs, message) })
	remove := dbtest.FailWrites(t, r.deps.DB, "media_file_probes", "INSERT")
	if err := r.scanGenericLibrary(context.Background(), library, logger, nil); err != nil {
		t.Fatal(err)
	}
	if r.loadKnownFiles(library.ID)["movies/Film.mkv"].probed {
		t.Fatal("failed completion was marked probed")
	}
	remove()
	if err := r.scanGenericLibrary(context.Background(), library, logger, nil); err != nil {
		t.Fatal(err)
	}
	var duration sql.NullInt64
	if err := r.deps.DB.QueryRow(`SELECT duration_seconds FROM media_files WHERE media_id = $1`, film).Scan(&duration); err != nil {
		t.Fatal(err)
	}
	if duration.Valid {
		t.Fatal("replacement retained stale duration")
	}
	logs = nil
	if err := r.scanGenericLibrary(context.Background(), library, logger, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "1 unchanged skipped") {
		t.Fatalf("successful durationless probe was not skipped: %v", logs)
	}
}

func TestProbeCompletionFailureRollsBackDetailsAndTracks(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	touch(t, root, "movies/probe.mkv")
	media := insertMedia(t, r, library, "Probe", "movie", "movies/probe.mkv")
	file := fileIDOf(t, r, media)
	if !r.replaceMediaTracks(file, []audioTrackRow{{index: 1, codec: "old"}}, nil) {
		t.Fatal("seed tracks")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nprintf '%s' '{\"format\":{\"duration\":\"240\"},\"streams\":[{\"index\":1,\"codec_type\":\"audio\",\"codec_name\":\"aac\"}]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	remove := dbtest.FailWrites(t, r.deps.DB, "media_file_probes", "INSERT")
	probed, err := r.probeAndStoreTracks(context.Background(), file, filepath.Join(root, "movies/probe.mkv"))
	if !probed || err == nil {
		t.Fatalf("storage failure mistaken for absent probe: %t, %v", probed, err)
	}
	var codec string
	if err := r.deps.DB.QueryRow(`SELECT codec FROM media_audio_tracks WHERE media_file_id=$1`, file).Scan(&codec); err != nil || codec != "old" {
		t.Fatalf("partial track write: %q, %v", codec, err)
	}
	remove()
	if _, err := r.probeAndStoreTracks(context.Background(), file, filepath.Join(root, "movies/probe.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := r.deps.DB.QueryRow(`SELECT codec FROM media_audio_tracks WHERE media_file_id=$1`, file).Scan(&codec); err != nil || codec != "aac" {
		t.Fatalf("retry tracks: %q, %v", codec, err)
	}
}

func TestFailedMusicProbeRetriesWithoutLosingOldTags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	r, library, root := newFilesystemScanner(t, "music")
	const path = "Artist/Album/Song.flac"
	touch(t, root, path)
	id := insertMedia(t, r, library, "Album", "music", path)
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET artist='Original', title='Original', genres='[]', isrc='', file_size=99, mtime=1, duration_seconds=9 WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for i, script := range []string{"exit 1", `printf '%s' '{"format":{"duration":"6","tags":{"title":"New"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"flac"}]}'`} {
		if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		var warnings []string
		err := r.refreshTrackTags(t.Context(), library, func(level, message string) {
			if level == "warn" {
				warnings = append(warnings, message)
			}
		})
		if i == 0 && (len(warnings) != 1 || !strings.Contains(warnings[0], "Song.flac")) || i == 1 && len(warnings) != 0 {
			t.Fatalf("pass %d: unexpected probe warnings %v", i, warnings)
		}
		if err != nil {
			t.Fatal(err)
		}
		var title string
		var dur, size int
		if err := r.deps.DB.QueryRow(`SELECT title,duration_seconds,file_size FROM media_files WHERE media_id=$1`, id).Scan(&title, &dur, &size); err != nil {
			t.Fatal(err)
		}
		if i == 0 && (title != "Original" || dur != 9 || size != 99) || i == 1 && (title != "New" || dur != 6 || size == 99) {
			t.Fatalf("pass %d: title %s, duration %d, size %d", i, title, dur, size)
		}
	}
}
