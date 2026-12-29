// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests which tracks the lyrics job asks about and what one answer reaches, since every avoidable request costs a free catalog

package api

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

type lyricsFixture struct {
	server  *Server
	library uuid.UUID
	album   uuid.UUID
	exec    func(query string, args ...any)
}

func newLyricsFixture(t *testing.T, lookups string) *lyricsFixture {
	t.Helper()
	f := newAuthzFixture(t)
	library, album := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		f.exec(query, args...)
	}
	exec(`INSERT INTO libraries (id, name, library_type, metadata_settings) VALUES ($1, 'lyrics-scratch', 'music', $2)`,
		library, lookups)
	exec(`INSERT INTO media (id, library_id, title, media_type, album_artist) VALUES ($1, $2, 'Zeit', 'music', 'Rammstein')`,
		album, library)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM media WHERE library_id = $1`, library)
		_, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, library)
	})
	// Lyrics files are only written where the admin opted into saving beside the media
	settings := defaultMetadataSettings()
	settings.StoreMode, settings.WriteNFO = "local", true
	f.server.metadataSettings.set(settings)
	return &lyricsFixture{server: f.server, library: library, album: album, exec: exec}
}

func (f *lyricsFixture) track(t *testing.T, title, isrc string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, duration_seconds, isrc)
	        VALUES ($1, $2, $3, $4, 'Rammstein', 437, $5)`,
		id, f.album, "music/"+id.String()+".flac", title, isrc)
	return id
}

func (f *lyricsFixture) lyricsOf(t *testing.T, fileID uuid.UUID) string {
	t.Helper()
	var lyrics, source string
	if err := f.server.db.QueryRow(`SELECT COALESCE(lyrics, ''), COALESCE(lyrics_source, '') FROM media_files WHERE id = $1`,
		fileID).Scan(&lyrics, &source); err != nil {
		t.Fatalf("read lyrics: %v", err)
	}
	if lyrics != "" && source != "lrclib" {
		t.Errorf("lyrics source = %q, want the fetched one", source)
	}
	return lyrics
}

func TestLyricsSweepAsksOnlyWhereItMay(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": true}`)
	wanted := f.track(t, "Zeit", "")
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, duration_seconds, lyrics)
	        VALUES ($1, $2, 'music/has.flac', 'Zick Zack', 'Rammstein', 200, 'already here')`, uuid.New(), f.album)
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, duration_seconds)
	        VALUES ($1, $2, 'music/silent.flac', 'Unknown length', 'Rammstein', 0)`, uuid.New(), f.album)

	libraries, err := f.server.lyricsLibraries(context.Background())
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	candidate, err := f.server.nextLyricsCandidate(context.Background(), libraries, uuid.Nil, time.Now().Add(-lyricsRetryWindow))
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if candidate == nil || candidate.fileID != wanted {
		t.Fatalf("candidate = %v, want only the track without lyrics and with a duration", candidate)
	}
	if candidate.query.Album != "Zeit" || candidate.query.Artist != "Rammstein" {
		t.Errorf("query = %+v, want the album and artist a match is proved against", candidate.query)
	}
	if candidates, err := f.server.lyricsCandidates(context.Background(), libraries, time.Now().Add(-lyricsRetryWindow)); err != nil || len(candidates) != 1 {
		t.Fatalf("candidate count = %d, %v, want only the missing track", len(candidates), err)
	}
}

// Libraries that may not look anything up online must not reach a third party for lyrics either
func TestLyricsSweepSkipsALibraryWithLookupsOff(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": false}`)
	f.track(t, "Zeit", "")

	libraries, err := f.server.lyricsLibraries(context.Background())
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	for _, id := range libraries {
		if id == f.library {
			t.Fatal("a library with online lookups off was asked about")
		}
	}
	if candidates, err := f.server.lyricsCandidates(context.Background(), libraries, time.Now().Add(-lyricsRetryWindow)); err != nil || len(candidates) != 0 {
		t.Errorf("candidate count = %d, %v, want none from this library", len(candidates), err)
	}
}

func TestLyricsAnswersAreStoredAndShared(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": true}`)
	const code = "DEA622200001"
	rip := f.track(t, "Zeit", code)
	duplicate := f.track(t, "Zeit", code)
	other := f.track(t, "Zick Zack", "")

	candidate := lyricsCandidate{fileID: rip, query: metadata.LyricsQuery{Title: "Zeit", ISRC: code}}
	if _, err := f.server.storeTrackLyrics(candidate, &metadata.LyricsResult{Synced: "[00:12.00] Wenn ein Wimpernschlag"}); err != nil {
		t.Fatal(err)
	}

	if got := f.lyricsOf(t, rip); got != "[00:12.00] Wenn ein Wimpernschlag" {
		t.Errorf("lyrics = %q, want the fetched text", got)
	}
	if got := f.lyricsOf(t, duplicate); got != "[00:12.00] Wenn ein Wimpernschlag" {
		t.Errorf("a second rip of the same recording = %q, want the same text without a second request", got)
	}
	if got := f.lyricsOf(t, other); got != "" {
		t.Errorf("another recording = %q, want nothing", got)
	}
}

// Unknown tracks are stamped, so the sweep moves past them instead of asking every night
func TestATrackWithoutLyricsIsNotAskedAboutAgain(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": true}`)
	unknown := f.track(t, "Zeit", "")
	if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: unknown, query: metadata.LyricsQuery{Title: "Zeit"}}, nil); err != nil {
		t.Fatal(err)
	}

	libraries, err := f.server.lyricsLibraries(context.Background())
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	if candidates, err := f.server.lyricsCandidates(context.Background(), libraries, time.Now().Add(-lyricsRetryWindow)); err != nil || len(candidates) != 0 {
		t.Errorf("candidate count = %d, %v, want the stamped track left alone", len(candidates), err)
	}

	f.exec(`UPDATE media_files SET lyrics_fetched_at = $2 WHERE id = $1`, unknown, time.Now().Add(-lyricsRetryWindow-time.Hour))
	if candidates, err := f.server.lyricsCandidates(context.Background(), libraries, time.Now().Add(-lyricsRetryWindow)); err != nil || len(candidates) != 1 {
		t.Errorf("candidate count = %d, %v, want the track asked about once its window passed", len(candidates), err)
	}
}

// Lookup failures must not stop the cursor reaching the remaining tracks
func TestLyricsCandidatesWalkForward(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": true}`)
	for i := range 3 {
		f.track(t, fmt.Sprintf("Track %d", i), "")
	}
	libraries, err := f.server.lyricsLibraries(context.Background())
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	after := uuid.Nil
	for range 3 {
		candidate, err := f.server.nextLyricsCandidate(context.Background(), libraries, after, time.Now().Add(-lyricsRetryWindow))
		if err != nil || candidate == nil {
			t.Fatalf("next candidate = %v, %v", candidate, err)
		}
		if candidate.fileID.String() <= after.String() {
			t.Fatal("the sweep revisited a pending track")
		}
		after = candidate.fileID
	}
	if candidate, err := f.server.nextLyricsCandidate(context.Background(), libraries, after, time.Now().Add(-lyricsRetryWindow)); err != nil || candidate != nil {
		t.Fatalf("candidate after all three = %v, %v", candidate, err)
	}
}

// Only an admin asking again may replace stored words, which keeps a local lyric safe from the catalog
func TestAskingAgainReplacesWhatTheSweepWouldKeep(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled": true}`)
	track := f.track(t, "Zeit", "")
	f.exec(`UPDATE media_files SET lyrics = 'stale words', lyrics_source = 'lrclib' WHERE id = $1`, track)

	if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: track}, &metadata.LyricsResult{Plain: "swept in"}); err != nil {
		t.Fatal(err)
	}
	if got := f.lyricsOf(t, track); got != "stale words" {
		t.Errorf("the sweep wrote %q over stored words, want it to leave them", got)
	}

	if err := f.server.replaceTrackLyrics(track, &metadata.LyricsResult{Synced: "[00:12.00] asked again"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got := f.lyricsOf(t, track); got != "[00:12.00] asked again" {
		t.Errorf("lyrics = %q, want the ones just asked for", got)
	}

	if err := f.server.replaceTrackLyrics(track, nil); err != nil {
		t.Fatalf("clear: %v", err)
	}
	var source *string
	if err := f.server.db.QueryRow(`SELECT lyrics_source FROM media_files WHERE id = $1`, track).Scan(&source); err != nil {
		t.Fatalf("read source: %v", err)
	}
	if got := f.lyricsOf(t, track); got != "" || source != nil {
		t.Errorf("lyrics = %q from %v, want an answer with no words to clear the track", got, source)
	}
}

func TestLyricsStateDescribesWhatATrackCarries(t *testing.T) {
	cases := []struct {
		name string
		text string
		want lyricsState
	}{
		{"timed lines follow the music", "[00:12.00] one\n[00:18.50] two", lyricsState{Present: true, Timed: true, Source: "lrclib"}},
		{"one stray tag is not a timeline", "[00:12.00] one\nplain", lyricsState{Present: true, Source: "lrclib"}},
		{"plain words are still words", "one\ntwo", lyricsState{Present: true, Source: "lrclib"}},
		{"nothing is nothing", "   ", lyricsState{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeLyrics(tc.text, "lrclib"); got != tc.want {
				t.Errorf("state = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLyricsSweepRetriesFailuresOnTheNextRun(t *testing.T) {
	for _, failure := range []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, ""},
		{"gateway error", http.StatusBadGateway, ""},
		{"invalid response", http.StatusOK, "{"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			f := newLyricsFixture(t, `{"lookups_enabled":true}`)
			track := f.track(t, "Zeit", "")
			later := f.track(t, "Zeit", "")
			if later.String() < track.String() {
				track, later = later, track
			}
			calls := 0
			interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Host != "lrclib.net" || req.URL.Query().Get("track_name") != "Zeit" {
					t.Fatalf("unexpected lyrics request: %s", req.URL)
				}
				status, body := failure.status, failure.body
				if calls > 1 {
					status, body = http.StatusOK, `{"trackName":"Zeit","artistName":"Rammstein","duration":437,"plainLyrics":"found after recovery"}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})

			f.server.sweepTrackLyrics(false)
			var stamp sql.NullTime
			if err := f.server.db.QueryRow(`SELECT lyrics_fetched_at FROM media_files WHERE id = $1`, track).Scan(&stamp); err != nil {
				t.Fatal(err)
			}
			if stamp.Valid {
				t.Fatal("a failed lookup was cached as a catalog answer")
			}
			if calls != 2 || f.lyricsOf(t, later) != "found after recovery" {
				t.Fatal("the failed track prevented a later track from receiving lyrics")
			}
			if done, total, found := lyricsFetchDone.Load(), lyricsFetchTotal.Load(), lyricsFetchFound.Load(); done != 2 || total != 2 || found != 1 {
				t.Fatalf("progress after failure = %d/%d, %d with lyrics", done, total, found)
			}
			f.server.sweepTrackLyrics(false)
			if calls != 3 || f.lyricsOf(t, track) != "found after recovery" {
				t.Fatalf("next sweep made %d total requests and did not recover the missing lyrics", calls)
			}
			if done, total, found := lyricsFetchDone.Load(), lyricsFetchTotal.Load(), lyricsFetchFound.Load(); done != 1 || total != 1 || found != 1 {
				t.Fatalf("progress after recovery = %d/%d, %d with lyrics", done, total, found)
			}
		})
	}
}

func TestLyricsSweepKeepsSavedAnswersAcrossRuns(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	first := f.track(t, "Zeit", "DEA622200001")
	second := f.track(t, "Zeit", "DEA622200001")
	cooling := f.track(t, "Zeit", "DEA622200001")
	f.exec(`UPDATE media_files SET lyrics_fetched_at = $2 WHERE id = $1`, cooling, time.Now().Add(-time.Hour))
	local := f.track(t, "Zick Zack", "")
	f.exec(`UPDATE media_files SET lyrics = 'local words', lyrics_source = 'local' WHERE id = $1`, local)
	calls := 0
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Query().Get("track_name") != "Zeit" {
			t.Fatalf("queried a track with local lyrics: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			`{"trackName":"Zeit","artistName":"Rammstein","duration":437,"plainLyrics":"saved words"}`))}, nil
	})

	f.server.sweepTrackLyrics(false)
	if calls != 1 {
		t.Fatalf("made %d requests for two copies of the same recording, want one", calls)
	}
	if done, total, found := lyricsFetchDone.Load(), lyricsFetchTotal.Load(), lyricsFetchFound.Load(); done != 2 || total != 2 || found != 2 {
		t.Fatalf("progress = %d/%d, %d with lyrics, want 2/2, 2 with lyrics", done, total, found)
	}
	for _, track := range []uuid.UUID{first, second, cooling} {
		if got := f.lyricsOf(t, track); got != "saved words" {
			t.Fatalf("stored lyrics = %q", got)
		}
	}
	restarted := &Server{db: f.server.db, config: f.server.config}
	restarted.sweepTrackLyrics(false)
	restarted.sweepTrackLyrics(true)
	if calls != 1 {
		t.Fatalf("made %d requests after restarting and running both job modes, want saved lyrics left alone", calls)
	}
}

func TestManualLyricsSweepRetriesOnlyMissingLyrics(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	track := f.track(t, "Zeit", "")
	f.exec(`UPDATE media_files SET lyrics_fetched_at = $2 WHERE id = $1`, track, time.Now().Add(-time.Hour))
	calls := 0
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			`{"trackName":"Zeit","artistName":"Rammstein","duration":437,"plainLyrics":"now available"}`))}, nil
	})

	f.server.sweepTrackLyrics(false)
	if calls != 0 {
		t.Fatalf("scheduled sweep ignored the negative cache with %d calls", calls)
	}
	f.server.sweepTrackLyrics(true)
	if calls != 1 || f.lyricsOf(t, track) != "now available" {
		t.Fatalf("manual sweep made %d calls and did not retry the missing lyrics", calls)
	}
}

func TestLyricsSweepCancellationLeavesTheTrackPending(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	track := f.track(t, "Zeit", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.server.background = ctx
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		cancel()
		if req.Context().Err() == nil {
			t.Error("lyrics request does not carry the sweep's cancellation")
		}
		return nil, context.Canceled
	})
	f.server.sweepTrackLyrics(false)
	var stamp sql.NullTime
	if err := f.server.db.QueryRow(`SELECT lyrics_fetched_at FROM media_files WHERE id = $1`, track).Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	if stamp.Valid {
		t.Fatal("a cancelled lookup was cached as a catalog answer")
	}
}

// Error answers are not stamped, so without a cap a pass would ask about every remaining track again next run
func TestLyricsSweepGivesUpOnARunOfFailures(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	for i := range lyricsFailureLimit + 3 {
		f.track(t, fmt.Sprintf("Zeit %d", i), "")
	}
	calls := 0
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	f.server.sweepTrackLyrics(false)
	if calls != lyricsFailureLimit {
		t.Fatalf("made %d requests against a catalog that only fails, want it to stop after %d", calls, lyricsFailureLimit)
	}
	var stamped int
	if err := f.server.db.QueryRow(`SELECT COUNT(*) FROM media_files WHERE lyrics_fetched_at IS NOT NULL`).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != 0 {
		t.Fatalf("%d failed lookups were cached as catalog answers", stamped)
	}
}

// Asking for a run is not the scheduled one, so it must not push the next night out a full interval
func TestAManualLyricsRunLeavesTheScheduleAlone(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	f.track(t, "Zeit", "")
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			`{"trackName":"Zeit","artistName":"Rammstein","duration":437,"plainLyrics":"found"}`))}, nil
	})
	ran := func() bool {
		_, ok := f.server.jobLastRuns()["lyrics_fetch"]
		return ok
	}

	f.server.sweepTrackLyrics(true)
	if ran() {
		t.Fatal("a manual run wrote the schedule stamp and delayed the next scheduled one")
	}
	f.server.sweepTrackLyrics(false)
	if !ran() {
		t.Fatal("a scheduled run did not record when it last ran")
	}
}

func TestFetchedLyricsAreSavedBesideEveryRecording(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	root := t.TempDir()
	f.server.config.MediaPath = root
	if err := os.Mkdir(filepath.Join(root, "music"), 0o755); err != nil {
		t.Fatal(err)
	}
	code := "DEA622200001"
	first, duplicate := f.track(t, "Zeit", code), f.track(t, "Zeit", code)
	for _, id := range []uuid.UUID{first, duplicate} {
		if err := os.WriteFile(filepath.Join(root, "music", id.String()+".flac"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: first, query: metadata.LyricsQuery{ISRC: code}}, &metadata.LyricsResult{Plain: "saved words"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{first, duplicate} {
		body, err := os.ReadFile(filepath.Join(root, "music", id.String()+".lrc"))
		if err != nil || !strings.Contains(string(body), "saved words") {
			t.Fatalf("sidecar %s = %q, %v", id, body, err)
		}
	}
}

func TestInstrumentalAnswerSurvivesEverySweep(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	track := f.track(t, "Zeit", "")
	if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: track}, &metadata.LyricsResult{Instrumental: true}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET lyrics_fetched_at = $2 WHERE id = $1`, track, time.Now().Add(-2*lyricsRetryWindow))
	libraries, err := f.server.lyricsLibraries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, retry := range []time.Time{time.Now().Add(-lyricsRetryWindow), time.Now()} {
		candidates, err := f.server.lyricsCandidates(context.Background(), libraries, retry)
		if err != nil || len(candidates) != 0 {
			t.Fatalf("instrumental candidates = %v, %v", candidates, err)
		}
	}
}

func TestSavedLyricsFillNewRipsWithoutRequests(t *testing.T) {
	for _, tc := range []struct{ source, text string }{
		{"lrclib", "saved words"}, {"local", "local words"}, {"instrumental", ""},
	} {
		t.Run(tc.source, func(t *testing.T) {
			f := newLyricsFixture(t, `{"lookups_enabled":true}`)
			code := "DEA622200002"
			original := f.track(t, "Zeit", code)
			f.exec(`UPDATE media_files SET lyrics = $2, lyrics_source = $3, lyrics_fetched_at = $4 WHERE id = $1`, original, tc.text, tc.source, time.Now().Add(-2*lyricsRetryWindow))
			later := f.track(t, "Zeit", code)
			calls := 0
			interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
				calls++
				return nil, fmt.Errorf("unexpected provider request %s", req.URL)
			})
			f.server.sweepTrackLyrics(false)
			var text, source string
			if err := f.server.db.QueryRow(`SELECT COALESCE(lyrics, ''), COALESCE(lyrics_source, '') FROM media_files WHERE id = $1`, later).Scan(&text, &source); err != nil {
				t.Fatal(err)
			}
			if calls != 0 || text != tc.text || source != tc.source {
				t.Fatalf("reused lyrics = %q from %q, requests = %d", text, source, calls)
			}
		})
	}
}

func TestLyricsSidecarBackfillAndWriteFailureKeepTheDatabase(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":false}`)
	root := t.TempDir()
	f.server.config.MediaPath = root
	track := f.track(t, "Zeit", "")
	settings := defaultMetadataSettings()
	settings.StoreMode, settings.WriteNFO = "local", false
	f.server.metadataSettings.set(settings)
	if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: track}, &metadata.LyricsResult{Plain: "saved words"}); err != nil {
		t.Fatal(err)
	}
	settings.WriteNFO = true
	f.server.metadataSettings.set(settings)
	calls := 0
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("unexpected provider request %s", req.URL)
	})
	f.server.fillNewTrackLyrics(f.library)
	if got := f.lyricsOf(t, track); got != "saved words" {
		t.Fatalf("lyrics after write failure = %q", got)
	}
	path := filepath.Join(root, "music", track.String()+".flac")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.server.fillNewTrackLyrics(f.library)
	if got := metadata.ReadLyricsSidecar(path); got != "saved words" {
		t.Fatalf("backfilled lyrics = %q", got)
	}
	if err := f.server.replaceTrackLyrics(track, &metadata.LyricsResult{Plain: "refreshed words"}); err != nil {
		t.Fatal(err)
	}
	if got := metadata.ReadLyricsSidecar(path); got != "refreshed words" {
		t.Fatalf("refreshed sidecar = %q", got)
	}
	if calls != 0 {
		t.Fatalf("export made %d provider requests", calls)
	}
}

func TestLyricsLocalSavingCanBeDisabled(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		writeNFO bool
	}{
		{"local", false}, {"cache", true}, {"cache", false},
	} {
		t.Run(fmt.Sprintf("%s_nfo_%v", tc.mode, tc.writeNFO), func(t *testing.T) {
			f := newLyricsFixture(t, `{"lookups_enabled":false}`)
			root := t.TempDir()
			f.server.config.MediaPath = root
			track := f.track(t, "Zeit", "")
			path := filepath.Join(root, "music", track.String()+".flac")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			calls := 0
			interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
				calls++
				return nil, fmt.Errorf("unexpected provider request %s", req.URL)
			})
			settings := defaultMetadataSettings()
			settings.StoreMode, settings.WriteNFO = tc.mode, tc.writeNFO
			f.server.metadataSettings.set(settings)
			if _, err := f.server.storeTrackLyrics(lyricsCandidate{fileID: track}, &metadata.LyricsResult{Plain: "saved words"}); err != nil {
				t.Fatal(err)
			}
			f.server.fillNewTrackLyrics(f.library)
			if _, err := os.Stat(metadata.LyricsSidecarPath(path)); !os.IsNotExist(err) {
				t.Fatalf("disabled local save wrote sidecar: %v", err)
			}
			if got := f.lyricsOf(t, track); got != "saved words" {
				t.Fatalf("disabled local save lost database text: %q", got)
			}
			if err := f.server.replaceTrackLyrics(track, &metadata.LyricsResult{Plain: "refreshed words"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(metadata.LyricsSidecarPath(path)); !os.IsNotExist(err) {
				t.Fatalf("disabled local refresh wrote sidecar: %v", err)
			}
			settings.StoreMode, settings.WriteNFO = "local", true
			f.server.metadataSettings.set(settings)
			f.server.fillNewTrackLyrics(f.library)
			if got := metadata.ReadLyricsSidecar(path); got != "refreshed words" {
				t.Fatalf("enabled local save = %q", got)
			}
			if calls != 0 {
				t.Fatalf("local saving made %d provider requests", calls)
			}
		})
	}
}

func TestLyricsExportBatchesRespectCancellation(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":false}`)
	root := t.TempDir()
	f.server.config.MediaPath = root
	if err := os.Mkdir(filepath.Join(root, "music"), 0o755); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for range 130 {
		track := f.track(t, "Zeit", "")
		path := filepath.Join(root, "music", track.String()+".flac")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE media_files SET lyrics = 'saved words', lyrics_source = 'lrclib' WHERE id = $1`, track)
		paths = append(paths, path)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.server.syncStoredLyrics(ctx, &f.library)
	for _, path := range paths {
		if _, err := os.Stat(metadata.LyricsSidecarPath(path)); !os.IsNotExist(err) {
			t.Fatalf("cancelled export wrote sidecar: %v", err)
		}
	}
	f.server.syncStoredLyrics(context.Background(), &f.library)
	for _, path := range paths {
		if got := metadata.ReadLyricsSidecar(path); got != "saved words" {
			t.Fatalf("batched sidecar %s = %q", path, got)
		}
	}
	if got := f.server.db.Stats().InUse; got != 0 {
		t.Fatalf("export kept %d database connections open", got)
	}
}

func TestLyricsScanNotificationsCoalesceWithoutBlocking(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":false}`)
	root := t.TempDir()
	f.server.config.MediaPath = root
	track := f.track(t, "Zeit", "")
	path := filepath.Join(root, "music", track.String()+".flac")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET lyrics = 'saved words', lyrics_source = 'lrclib' WHERE id = $1`, track)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f.server.background = ctx
	f.server.db.SetMaxOpenConns(1)
	connection, err := f.server.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	waits := f.server.db.Stats().WaitCount
	returned := make(chan struct{})
	go func() { f.server.queueTrackLyrics(f.library); close(returned) }()
	select {
	case <-returned:
	case <-ctx.Done():
		t.Fatal("scan notification waited for lyrics database work")
	}
	for f.server.db.Stats().WaitCount == waits {
		select {
		case <-ctx.Done():
			t.Fatal("lyrics worker did not start")
		case <-time.After(time.Millisecond):
		}
	}
	for range 100 {
		f.server.queueTrackLyrics(f.library)
	}
	f.server.lyricsSyncMu.Lock()
	pending, running := len(f.server.lyricsSyncPending), f.server.lyricsSyncRunning
	f.server.lyricsSyncMu.Unlock()
	if pending != 1 || !running {
		t.Fatalf("queued workers = %v, pending libraries = %d", running, pending)
	}
	if _, err := connection.ExecContext(ctx, `UPDATE media_files SET lyrics = 'changed during scan' WHERE id = $1`, track); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if !f.server.backgroundWork.Wait(ctx) {
		t.Fatal("lyrics queue did not drain")
	}
	if got := metadata.ReadLyricsSidecar(path); got != "changed during scan" {
		t.Fatalf("completed scan lyrics = %q", got)
	}
	f.server.lyricsSyncMu.Lock()
	pending, running = len(f.server.lyricsSyncPending), f.server.lyricsSyncRunning
	f.server.lyricsSyncMu.Unlock()
	if pending != 0 || running {
		t.Fatalf("finished workers = %v, pending libraries = %d", running, pending)
	}
}

func TestOnlyFetchedLyricsAreExportedBesideTheTrack(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":false}`)
	root := t.TempDir()
	f.server.config.MediaPath = root
	settings := defaultMetadataSettings()
	settings.StoreMode, settings.WriteNFO = "local", true
	f.server.metadataSettings.set(settings)
	paths := map[string]string{}
	for _, source := range []string{"lrclib", "local"} {
		track := f.track(t, "Zeit "+source, "")
		f.exec(`UPDATE media_files SET lyrics = 'some words', lyrics_source = $2 WHERE id = $1`, track, source)
		path := filepath.Join(root, "music", track.String()+".flac")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		paths[source] = metadata.LyricsSidecarPath(path)
	}

	f.server.syncStoredLyrics(t.Context(), nil)
	if _, err := os.Stat(paths["lrclib"]); err != nil {
		t.Errorf("fetched lyrics were not written beside their track: %v", err)
	}
	if _, err := os.Stat(paths["local"]); !os.IsNotExist(err) {
		t.Errorf("lyrics that came from the file were written out a second time: %v", err)
	}
}

// Unmounted shares fail every track the same way, and the log would hold two thousand lines
func TestLyricsExportStopsAfterARunOfWriteFailures(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":false}`)
	root := filepath.Join(t.TempDir(), "not-mounted")
	f.server.config.MediaPath = root
	settings := defaultMetadataSettings()
	settings.StoreMode, settings.WriteNFO = "local", true
	f.server.metadataSettings.set(settings)
	for i := range lyricsFailureLimit + 4 {
		track := f.track(t, fmt.Sprintf("Zeit %d", i), "")
		f.exec(`UPDATE media_files SET lyrics = 'some words', lyrics_source = 'lrclib' WHERE id = $1`, track)
	}
	f.server.syncStoredLyrics(t.Context(), nil)
	lines := 0
	for _, entry := range logbuffer.Snapshot(0) {
		if strings.Contains(entry.Message, root) {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("an unreachable media root logged %d lines about it, want one summary", lines)
	}
}

func TestAScheduledLyricsRunIsStampedEvenWhenItsBudgetRunsOut(t *testing.T) {
	f := newLyricsFixture(t, `{"lookups_enabled":true}`)
	f.track(t, "Zeit", "")
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("a pass without budget asked the catalog for %s", req.URL)
	})
	previous := lyricsSweepBudget
	lyricsSweepBudget = time.Nanosecond
	t.Cleanup(func() { lyricsSweepBudget = previous })

	f.server.sweepTrackLyrics(false)
	if _, ok := f.server.jobLastRuns()["lyrics_fetch"]; !ok {
		t.Fatal("a scheduled run that ran out of budget left no stamp, so it is due again at once")
	}
}
