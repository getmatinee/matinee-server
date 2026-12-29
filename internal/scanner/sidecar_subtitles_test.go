// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for sidecar subtitle indexing and the per-scan reconcile that follows files dropped beside or removed from indexed media

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

func TestTrackReplacementRollsBackOnInvalidRows(t *testing.T) {
	r, library, _ := newFilesystemScanner(t, "movie")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film.mkv")
	var fileID uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE media_id = $1`, film).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if !r.replaceMediaTracks(fileID, []audioTrackRow{{index: 1, language: "en"}}, nil) {
		t.Fatal("seed audio track")
	}
	if r.replaceMediaTracks(fileID, []audioTrackRow{{index: 2}, {index: 2}}, nil) {
		t.Error("duplicate track indices reported success")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_audio_tracks WHERE media_file_id = $1 AND track_index = 1 AND language = 'en'`, fileID); n != 1 {
		t.Error("an invalid replacement removed the original audio track")
	}
}

func TestSidecarSubtitleRows(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Film (2001).mkv")
	for _, name := range []string{"Film (2001).mkv", "Film (2001).en.srt", "Film (2001).de.forced.srt", "Film (2001).vtt", "Other.en.srt", "Film (2001).nfo"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	// Sidecars follow the embedded streams, so the index continues after them
	rows := sidecarRowsFrom(transcode.DiscoverSidecarSubtitles(video), 3)
	if len(rows) != 3 {
		t.Fatalf("got %d sidecar rows, want 3 (the other film's and the nfo are not ours)", len(rows))
	}
	byPath := map[string]subtitleTrackRow{}
	for _, row := range rows {
		byPath[filepath.Base(row.sourcePath)] = row
		if row.index < 3 {
			t.Errorf("%s sits at index %d inside the embedded range", row.sourcePath, row.index)
		}
	}
	if en := byPath["Film (2001).en.srt"]; en.language != "en" || en.codec != "subrip" || en.forced {
		t.Errorf("en.srt = %+v, want language en, codec subrip, not forced", en)
	}
	if de := byPath["Film (2001).de.forced.srt"]; de.language != "de" || !de.forced {
		t.Errorf("de.forced.srt = %+v, want language de and forced", de)
	}
	if vtt := byPath["Film (2001).vtt"]; vtt.codec != "webvtt" || vtt.language != "und" {
		t.Errorf("bare .vtt = %+v, want codec webvtt and an undetermined language", vtt)
	}
	for ext, want := range map[string]string{"SRT": "subrip", "vtt": "webvtt", "ass": "ass", "ssa": "ass", "sub": "sub"} {
		if got := sidecarSubtitleCodec(ext); got != want {
			t.Errorf("codec for %s = %q, want %q", ext, got, want)
		}
	}
}

func TestReconcileSidecarSubtitlesKeepsUnavailableFolders(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	touch(t, root, "movies/Film/Film.mkv")
	touch(t, root, "movies/Film/Film.en.srt")
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film/Film.mkv")
	r.reconcileSidecarSubtitles(context.Background(), library)
	query := `SELECT COUNT(*) FROM media_subtitle_tracks WHERE media_file_id IN (SELECT id FROM media_files WHERE media_id = $1)`
	if countRows(t, r, query, film) != 1 {
		t.Fatal("expected a discovered sidecar")
	}
	if err := os.Rename(filepath.Join(root, "movies"), filepath.Join(root, "offline")); err != nil {
		t.Fatal(err)
	}
	r.reconcileSidecarSubtitles(context.Background(), library)
	if countRows(t, r, query, film) != 1 {
		t.Fatal("an unavailable folder deleted the subtitle")
	}
}

func TestReconcileSidecarSubtitlesFollowsTheFolder(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	touch(t, root, "movies/Film/Film.mkv")
	// Sidecar discovery is memoized on the folder mtime and test edits are not seconds apart, so the clock is advanced by hand
	var edits time.Duration
	bump := func() {
		edits += time.Second
		stamp := time.Now().Add(edits)
		if err := os.Chtimes(filepath.Join(root, "movies/Film"), stamp, stamp); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	film := insertMedia(t, r, library, "Film", "movie", "movies/Film/Film.mkv")
	var fileID string
	if err := r.deps.DB.QueryRow(`SELECT id FROM media_files WHERE media_id = $1`, film).Scan(&fileID); err != nil {
		t.Fatalf("file id: %v", err)
	}
	// An embedded track the probe already stored keeps its index
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media_subtitle_tracks (media_file_id, track_index, language, codec, default_track, forced_track, created_at)
		VALUES ($1, 0, 'en', 'subrip', TRUE, FALSE, NOW())
	`, fileID); err != nil {
		t.Fatalf("seed embedded track: %v", err)
	}
	sidecars := func() []string {
		rows, err := r.deps.DB.Query(`SELECT source_path FROM media_subtitle_tracks WHERE media_file_id = $1 AND source_path IS NOT NULL ORDER BY track_index`, fileID)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var paths []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatalf("scan: %v", err)
			}
			paths = append(paths, filepath.Base(p))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		return paths
	}

	touch(t, root, "movies/Film/Film.de.srt")
	bump()
	r.reconcileSidecarSubtitles(context.Background(), library)
	if got := sidecars(); len(got) != 1 || got[0] != "Film.de.srt" {
		t.Fatalf("after dropping a sidecar the rows are %v, want the one file", got)
	}
	var idx int
	if err := r.deps.DB.QueryRow(`SELECT track_index FROM media_subtitle_tracks WHERE media_file_id = $1 AND source_path IS NOT NULL`, fileID).Scan(&idx); err != nil || idx != 1 {
		t.Errorf("sidecar index = %d (%v), want 1 after the embedded track", idx, err)
	}

	touch(t, root, "movies/Film/Film.fr.srt")
	bump()
	r.reconcileSidecarSubtitles(context.Background(), library)
	if got := sidecars(); len(got) != 2 {
		t.Fatalf("after a second sidecar the rows are %v, want two", got)
	}

	if err := os.Remove(filepath.Join(root, "movies/Film/Film.de.srt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	bump()
	r.reconcileSidecarSubtitles(context.Background(), library)
	if got := sidecars(); len(got) != 1 || got[0] != "Film.fr.srt" {
		t.Fatalf("after removing a sidecar the rows are %v, want the remaining one", got)
	}
	var embedded int
	if err := r.deps.DB.QueryRow(`SELECT COUNT(*) FROM media_subtitle_tracks WHERE media_file_id = $1 AND source_path IS NULL`, fileID).Scan(&embedded); err != nil || embedded != 1 {
		t.Errorf("embedded tracks = %d, the reconcile must never touch them", embedded)
	}

	// Folders without any subtitle file are skipped unless stored rows still have to go
	if err := os.Remove(filepath.Join(root, "movies/Film/Film.fr.srt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	bump()
	r.reconcileSidecarSubtitles(context.Background(), library)
	if got := sidecars(); len(got) != 0 {
		t.Fatalf("after removing the last sidecar the rows are %v, want none", got)
	}
}

// NFOs without stream details say nothing, so the tracks an earlier probe found have to stay
func TestNFOFallbackKeepsTracksItCannotReplace(t *testing.T) {
	r, library, _ := newFilesystemScanner(t, "tv")
	film := insertMedia(t, r, library, "Episode", "tv_series", "tv/Show/S01E01.mkv")
	fileID := fileIDOf(t, r, film)
	if !r.replaceMediaTracks(fileID, []audioTrackRow{{index: 0, language: "en"}}, []subtitleTrackRow{{index: 0, language: "de"}}) {
		t.Fatal("seed tracks")
	}
	for _, meta := range []*metadata.EpisodeNFOData{nil, {}} {
		r.updateMediaTracks(fileID, meta)
		if n := countRows(t, r, `SELECT COUNT(*) FROM media_audio_tracks WHERE media_file_id = $1`, fileID); n != 1 {
			t.Errorf("audio tracks = %d after an empty NFO, want the probed track kept", n)
		}
		if n := countRows(t, r, `SELECT COUNT(*) FROM media_subtitle_tracks WHERE media_file_id = $1`, fileID); n != 1 {
			t.Errorf("subtitle tracks = %d after an empty NFO, want the probed track kept", n)
		}
	}
}
