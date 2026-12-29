// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the prune cadence, sidecar subtitle memo, keyframe cache eviction, audio channel layout and offered track lists

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCacheCleanupPreservesUnrelatedFiles(t *testing.T) {
	for _, operation := range []string{"startup", "budget"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			sessionID := uuid.NewString()
			paths := []string{"matinee.db", "media/film.mkv", sessionID + "/v0/seg000.ts"}
			old := time.Now().Add(-time.Hour)
			for _, rel := range paths {
				path := filepath.Join(root, rel)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("keep unrelated data"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			if operation == "startup" {
				purgeCacheDir(root)
			} else {
				m := &Manager{cfg: ManagerConfig{CacheDir: root, MaxCacheBytes: 1}}
				m.pruneCache()
			}
			for _, rel := range paths[:2] {
				if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
					t.Errorf("unrelated file %s was removed: %v", rel, err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, paths[2])); !os.IsNotExist(err) {
				t.Errorf("orphaned session segment remains: %v", err)
			}
		})
	}
}

func TestPruneInterval(t *testing.T) {
	if got := pruneInterval(0, 10<<30); got != 10*time.Minute {
		t.Errorf("empty cache interval = %v, want 10m", got)
	}
	if got := pruneInterval(4<<30, 10<<30); got != 10*time.Minute {
		t.Errorf("under-half cache interval = %v, want 10m", got)
	}
	if got := pruneInterval(5<<30, 10<<30); got != time.Minute {
		t.Errorf("half-full cache interval = %v, want 1m", got)
	}
	if got := pruneInterval(12<<30, 10<<30); got != time.Minute {
		t.Errorf("over-budget cache interval = %v, want 1m", got)
	}
}

func TestDiscoverSidecarSubtitlesMemo(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(filepath.Join(dir, "Movie.en.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	subs := DiscoverSidecarSubtitles(video)
	if len(subs) != 1 || subs[0].Language != "en" {
		t.Fatalf("initial discovery = %+v, want one English subtitle", subs)
	}

	entry, cached := sidecarCache.get(video, func(sidecarCacheEntry) bool { return true })
	if !cached {
		t.Fatal("discovery result was not cached")
	}
	again := DiscoverSidecarSubtitles(video)
	if len(again) != 1 {
		t.Fatalf("cached discovery = %+v, want one subtitle", again)
	}

	// Adding a sidecar bumps the directory mtime and invalidates the entry
	if err := os.WriteFile(filepath.Join(dir, "Movie.de.forced.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newer := time.Unix(0, entry.dirMtime).Add(2 * time.Second)
	if err := os.Chtimes(dir, newer, newer); err != nil {
		t.Fatal(err)
	}
	refreshed := DiscoverSidecarSubtitles(video)
	if len(refreshed) != 2 {
		t.Fatalf("post-change discovery found %d subtitles, want 2", len(refreshed))
	}
	var foundForced bool
	for _, s := range refreshed {
		if s.Forced && s.Language == "de" && strings.Contains(s.Name, "Forced") {
			foundForced = true
		}
	}
	if !foundForced {
		t.Errorf("forced German subtitle missing from %+v", refreshed)
	}
}

func TestAudioRenditionLayout(t *testing.T) {
	cases := []struct {
		source, channels, bitrate int
	}{
		{0, 2, 160},
		{1, 2, 160},
		{2, 2, 160},
		{6, 6, 384},
		{3, 3, 384},
		{8, 6, 384},
	}
	for _, c := range cases {
		ch, br := audioRenditionLayout(c.source)
		if ch != c.channels || br != c.bitrate {
			t.Errorf("audioRenditionLayout(%d) = (%d, %d), want (%d, %d)", c.source, ch, br, c.channels, c.bitrate)
		}
	}
}

func trackInfo() *MediaInfo {
	return &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 1, CodecType: "audio", CodecName: "aac", Language: "eng", Default: true},
		{Index: 2, CodecType: "audio", CodecName: "ac3", Language: "ger", Channels: 6},
		{Index: 3, CodecType: "subtitle", CodecName: "mov_text", Language: "eng"},
		{Index: 4, CodecType: "subtitle", CodecName: "hdmv_pgs_subtitle", Language: "ger"},
	}}
}

func TestBuildAudioRenditionsPreferredTrack(t *testing.T) {
	info := trackInfo()
	base := buildAudioRenditions(info, nil, "")
	if len(base) != 2 || !base[0].Default || base[1].Default {
		t.Fatalf("without a preference the source default must win, got %+v", base)
	}

	wanted := 2
	picked := buildAudioRenditions(info, &wanted, "")
	if picked[0].Default || !picked[1].Default {
		t.Errorf("stream 2 requested, defaults are %v/%v", picked[0].Default, picked[1].Default)
	}
	if picked[1].StreamIndex != 2 {
		t.Errorf("selected rendition maps stream %d, want 2", picked[1].StreamIndex)
	}

	unknown := 9
	fallback := buildAudioRenditions(info, &unknown, "")
	if !fallback[0].Default || fallback[1].Default {
		t.Errorf("an unmatched index must leave the source default alone, got %+v", fallback)
	}
}

func TestBuildAudioRenditionsSingleDefault(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 1, CodecType: "audio", CodecName: "aac", Default: true},
		{Index: 2, CodecType: "audio", CodecName: "aac", Default: true},
		{Index: 3, CodecType: "audio", CodecName: "aac", Default: true},
	}}
	out := buildAudioRenditions(info, nil, "")
	defaults := 0
	for _, a := range out {
		if a.Default {
			defaults++
		}
	}
	if defaults != 1 || !out[0].Default {
		t.Errorf("got %d defaults in %+v, want only the first", defaults, out)
	}
}

func TestBuildSubtitleRenditionsMergesSidecars(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Film.mp4")
	if err := os.WriteFile(filepath.Join(dir, "Film.fr.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	subs := BuildSubtitleRenditions(trackInfo(), video)
	if len(subs) != 3 {
		t.Fatalf("got %d subtitles, want both embedded streams plus the sidecar: %+v", len(subs), subs)
	}
	if subs[0].StreamIndex != 3 || subs[0].SourcePath != "" || subs[0].BurnIn {
		t.Errorf("first entry should be the embedded text stream 3, got %+v", subs[0])
	}
	if subs[1].StreamIndex != 4 || !subs[1].BurnIn {
		t.Errorf("second entry should be the embedded bitmap stream 4 flagged for burn-in, got %+v", subs[1])
	}
	if subs[2].Language != "fr" || subs[2].SourcePath == "" || subs[2].BurnIn {
		t.Errorf("third entry should be the French sidecar, got %+v", subs[2])
	}
}

func TestSubtitleVTTArgs(t *testing.T) {
	embedded := strings.Join(subtitleVTTArgs("/media/Film.mp4", SubtitleRendition{StreamIndex: 3}, "/tmp/s0.vtt"), " ")
	if !strings.Contains(embedded, "-i /media/Film.mp4") || !strings.Contains(embedded, "-map 0:3") {
		t.Errorf("embedded args = %q", embedded)
	}
	sidecar := strings.Join(subtitleVTTArgs("/media/Film.mp4", SubtitleRendition{StreamIndex: 3, SourcePath: "/media/Film.fr.srt"}, "pipe:1"), " ")
	if !strings.Contains(sidecar, "-i /media/Film.fr.srt") || !strings.Contains(sidecar, "-map 0:0") {
		t.Errorf("sidecar args = %q", sidecar)
	}
}

func TestAudioEncodeArgsChannels(t *testing.T) {
	args := strings.Join(audioEncodeArgs(384, 6), " ")
	if !strings.Contains(args, "-ac 6") || !strings.Contains(args, "-b:a 384k") {
		t.Errorf("surround args = %q", args)
	}
	args = strings.Join(audioEncodeArgs(0, 0), " ")
	if !strings.Contains(args, "-ac 2") || !strings.Contains(args, "-b:a 160k") {
		t.Errorf("default args = %q", args)
	}
}

func TestPruneCacheDropsTheManagerLockBeforeAskingWriters(t *testing.T) {
	m := newTestManager(t)
	m.cfg.MaxCacheBytes = 1 << 30
	sess := m.newTestSession(t, uuid.NewString(), time.Now())
	sess.Variants = []Variant{{Name: "v0"}}
	writer := sess.videoWriter(0)

	writer.mu.Lock()
	pruned := make(chan struct{})
	go func() {
		defer close(pruned)
		m.pruneCache()
	}()
	time.Sleep(50 * time.Millisecond)

	free := make(chan struct{})
	go func() {
		defer close(free)
		m.liveSessions()
	}()
	patience := time.NewTimer(2 * time.Second)
	defer patience.Stop()
	select {
	case <-free:
	case <-patience.C:
		t.Error("the manager lock was held while the sweep waited on a writer")
	}
	writer.mu.Unlock()
	<-pruned
}

func TestSubtitleExtractionFailureBacksOffTheTrack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	m := newTestManager(t)
	dir := t.TempDir()
	attempts := filepath.Join(dir, "attempts")
	m.cfg.FFmpegPath = filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(m.cfg.FFmpegPath, []byte("#!/bin/sh\necho attempt >> "+attempts+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spawned := func() int {
		data, err := os.ReadFile(attempts)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "attempt")
	}
	sess := m.newTestSession(t, uuid.NewString(), time.Now())
	sess.InputPath = filepath.Join(dir, "film.mkv")
	sess.Subtitles = []SubtitleRendition{{}}

	if _, err := sess.EnsureSubtitle(context.Background(), 0); err == nil {
		t.Fatal("a failed extraction reported success")
	}
	if got := spawned(); got != 1 {
		t.Fatalf("the first request spawned %d ffmpegs, want 1", got)
	}

	_, err := sess.EnsureSubtitle(context.Background(), 0)
	var failure *SubtitleFailure
	if !errors.As(err, &failure) || !errors.Is(err, ErrSubtitleBackoff) {
		t.Fatalf("second request returned %v, want the back-off", err)
	}
	if failure.RetryAfter <= 0 || failure.RetryAfter > subtitleFailBackoff {
		t.Errorf("retry after %v, want it inside the %v window", failure.RetryAfter, subtitleFailBackoff)
	}
	if got := spawned(); got != 1 {
		t.Fatalf("a request inside the back-off spawned ffmpeg again: %d attempts", got)
	}

	marker := m.subtitleFailPath(sess.InputPath, sess.Subtitles[0])
	expired := time.Now().Add(-subtitleFailBackoff - time.Minute)
	if err := os.Chtimes(marker, expired, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.EnsureSubtitle(context.Background(), 0); err == nil {
		t.Fatal("the retry after the window reported success")
	}
	if got := spawned(); got != 2 {
		t.Errorf("an expired window spawned %d ffmpegs in total, want 2", got)
	}
}

func TestSubtitleFailureDoesNotCacheAnEmptyTrack(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint("cancelled=", cancelled), func(t *testing.T) {
			m := newTestManager(t)
			m.cfg.FFmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
			sess := m.newTestSession(t, "subtitle", time.Now())
			sess.Subtitles = []SubtitleRendition{{}}
			ctx := context.Background()
			if cancelled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if _, err := sess.EnsureSubtitle(ctx, 0); err == nil {
				t.Error("extraction failure reported success")
			}
			path := filepath.Join(sess.Dir, "s0.vtt")
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("failed track cached: %v", err)
			}
			if _, err := sess.EnsureSubtitle(context.Background(), 0); err == nil {
				t.Error("retry reused empty cache")
			}
		})
	}
}
