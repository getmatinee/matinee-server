// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the intro-detection re-queue rule, the windowed season analysis and the track tables' composite key

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/introdetect"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type seasonFixture struct {
	server   *Server
	seasonID uuid.UUID
	fileIDs  []uuid.UUID
}

func TestIntroStatusExposesCurrentFileFailuresAndRetryTime(t *testing.T) {
	f := newSeasonFixture(t)
	for _, id := range f.fileIDs {
		if err := f.server.recordAnalysisFailure(f.server.db, id, "Unreadable audio"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.server.db.Exec(`UPDATE media_files SET file_size = 123 WHERE id = $1`, f.fileIDs[1]); err != nil {
		t.Fatal(err)
	}
	var mediaID uuid.UUID
	if err := f.server.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, f.fileIDs[0]).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/intro-status", nil)
	c.Params = gin.Params{{Key: "id", Value: mediaID.String()}}
	f.server.getAdminIntroStatus(c)
	var response struct {
		Seasons []struct {
			Failures []struct {
				MediaFileID uuid.UUID `json:"media_file_id"`
				Error       string    `json:"error"`
				RetryAfter  time.Time `json:"retry_after"`
			} `json:"failures"`
		} `json:"seasons"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatal(recorder.Code, recorder.Body.String())
	}
	if len(response.Seasons) != 1 || len(response.Seasons[0].Failures) != 1 {
		t.Fatal("status included a superseded file failure", recorder.Body.String())
	}
	failure := response.Seasons[0].Failures[0]
	if failure.MediaFileID != f.fileIDs[0] || failure.Error != "Unreadable audio" || !failure.RetryAfter.After(time.Now()) {
		t.Fatalf("incorrect failure status: %+v", failure)
	}
}

func newSeasonFixture(t *testing.T) *seasonFixture {
	t.Helper()
	return newSeasonFixtureWith(t, 2)
}

func newSeasonFixtureWith(t *testing.T, files int) *seasonFixture {
	t.Helper()
	db := dbtest.Open(t)
	server := &Server{db: db, background: context.Background()}

	libraryID, mediaID, seriesID, seasonID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'introdetect-scratch', 'tv')`, libraryID)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Introdetect Show', 'tv_series')`,
		mediaID, libraryID)
	exec(`INSERT INTO tv_series (id, media_id, total_seasons, total_episodes, root_path) VALUES ($1, $2, 1, 2, $3)`,
		seriesID, mediaID, "tv/introdetect-show")
	exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)

	f := &seasonFixture{server: server, seasonID: seasonID}
	for i := range files {
		fileID, episodeID := uuid.New(), uuid.New()
		exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, 1200)`,
			fileID, mediaID, "tv/introdetect-"+mediaID.String()+"/e"+fileID.String()+".mkv")
		exec(`INSERT INTO tv_episodes (id, season_id, media_file_id, episode_number, title) VALUES ($1, $2, $3, $4, 'Ep')`,
			episodeID, seasonID, fileID, i+1)
		f.fileIDs = append(f.fileIDs, fileID)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM tv_episodes WHERE season_id = $1`, seasonID)
		_, _ = db.Exec(`DELETE FROM media_files WHERE media_id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})
	return f
}

func (f *seasonFixture) queued(t *testing.T) bool {
	t.Helper()
	seasons, err := f.server.pendingIntroSeasons()
	if err != nil {
		t.Fatalf("pending seasons: %v", err)
	}
	for _, season := range seasons {
		if season.id == f.seasonID {
			return true
		}
	}
	return false
}

// Seasons leave the sweep only when every episode file carries the stamp, and finding no segments must not keep them queued
func TestSeasonRequeueKeysOnTheAnalysedStamp(t *testing.T) {
	f := newSeasonFixture(t)

	if !f.queued(t) {
		t.Fatal("a fresh season was not queued for analysis")
	}

	if err := f.server.stampAnalysed(f.server.db, f.fileIDs[0]); err != nil {
		t.Fatal(err)
	}
	if !f.queued(t) {
		t.Fatal("a season with an unanalysed file left the queue")
	}

	// Both analysed with no segments found at all, which must not re-queue the season forever
	if err := f.server.stampAnalysed(f.server.db, f.fileIDs[1]); err != nil {
		t.Fatal(err)
	}
	if f.queued(t) {
		t.Fatal("a fully analysed season without findings stayed queued")
	}

	// The admin re-run wipe clears the stamps, which queues the season again
	if _, err := f.server.db.Exec(`
		UPDATE media_files SET segments_analysed_at = NULL
		WHERE id IN (SELECT media_file_id FROM tv_episodes WHERE season_id = $1 AND media_file_id IS NOT NULL)
	`, f.seasonID); err != nil {
		t.Fatalf("clear stamps: %v", err)
	}
	if !f.queued(t) {
		t.Fatal("clearing the stamps did not re-queue the season")
	}
}

func (f *seasonFixture) episodes() []introdetect.Episode {
	eps := make([]introdetect.Episode, len(f.fileIDs))
	for i, id := range f.fileIDs {
		eps[i] = introdetect.Episode{MediaFileID: id, Path: "/nonexistent/" + id.String(), Duration: 1200}
	}
	return eps
}

func (f *seasonFixture) stamped(t *testing.T, fileID uuid.UUID) bool {
	t.Helper()
	var stamped bool
	if err := f.server.db.QueryRow(
		`SELECT segments_analysed_at IS NOT NULL FROM media_files WHERE id = $1`, fileID).Scan(&stamped); err != nil {
		t.Fatalf("read stamp: %v", err)
	}
	return stamped
}

// Skip markers of one file as segment type to start second
func (f *seasonFixture) segments(t *testing.T, fileID uuid.UUID) map[string]float64 {
	t.Helper()
	rows, err := f.server.db.Query(
		`SELECT segment_type, start_seconds FROM media_segments WHERE media_file_id = $1`, fileID)
	if err != nil {
		t.Fatalf("read segments: %v", err)
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var kind string
		var start float64
		if err := rows.Scan(&kind, &start); err != nil {
			t.Fatalf("scan segment: %v", err)
		}
		out[kind] = start
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("segments: %v", err)
	}
	return out
}

// Records the windows it saw and answers each from the table, or fails one with the deadline after a partial answer
type fakeAnalyzer struct {
	seen    [][]uuid.UUID
	intros  map[uuid.UUID]float64
	failAt  int
	partial int
}

func (a *fakeAnalyzer) analyze(_ context.Context, window []introdetect.Episode) ([]introdetect.Result, error) {
	ids := make([]uuid.UUID, len(window))
	for i, ep := range window {
		ids[i] = ep.MediaFileID
	}
	a.seen = append(a.seen, ids)
	results := make([]introdetect.Result, len(window))
	for i, ep := range window {
		results[i].MediaFileID = ep.MediaFileID
		if start, ok := a.intros[ep.MediaFileID]; ok {
			results[i].Intro = &introdetect.Segment{Start: start, End: start + 60, Source: "fingerprint"}
		}
	}
	if a.failAt > 0 && len(a.seen) == a.failAt {
		return results[:a.partial], context.DeadlineExceeded
	}
	return results, nil
}

// Seasons split into consecutive windows at episode boundaries, and one that fits a window stays whole
func TestIntroWindowsSplitAtEpisodeBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		episodes int
		size     int
		want     []int
	}{
		{"empty season has no window", 0, 100, nil},
		{"short season stays whole", 2, 100, []int{2}},
		{"exact multiple stays whole", 100, 100, []int{100}},
		{"one over the size starts a second window", 101, 100, []int{100, 1}},
		{"long season fills windows in order", 250, 100, []int{100, 100, 50}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eps := make([]introdetect.Episode, tc.episodes)
			for i := range eps {
				eps[i].MediaFileID = uuid.New()
			}
			windows := partitionEpisodes(eps, tc.size)
			if len(windows) != len(tc.want) {
				t.Fatalf("got %d windows, want %d", len(windows), len(tc.want))
			}
			next := 0
			for w, window := range windows {
				if len(window) != tc.want[w] {
					t.Errorf("window %d has %d episodes, want %d", w, len(window), tc.want[w])
				}
				for _, ep := range window {
					if ep.MediaFileID != eps[next].MediaFileID {
						t.Fatalf("window %d broke the episode order", w)
					}
					next++
				}
			}
		})
	}
}

// Windows whose files all carry the stamp never reach the analyzer
func TestIntroWindowWithAllFilesStampedIsSkipped(t *testing.T) {
	f := newSeasonFixtureWith(t, 4)
	if err := f.server.stampAnalysed(f.server.db, f.fileIDs[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.server.stampAnalysed(f.server.db, f.fileIDs[1]); err != nil {
		t.Fatal(err)
	}
	analysed := map[uuid.UUID]bool{f.fileIDs[0]: true, f.fileIDs[1]: true}

	fake := &fakeAnalyzer{}
	windows := partitionEpisodes(f.episodes(), 2)
	if _, err := f.server.analyseSeasonWindows(f.seasonID, "show season 1", windows, analysed, fake.analyze); err != nil {
		t.Fatalf("analyse: %v", err)
	}
	if len(fake.seen) != 1 {
		t.Fatalf("analyzer saw %d windows, want only the unstamped one", len(fake.seen))
	}
	if fake.seen[0][0] != f.fileIDs[2] || fake.seen[0][1] != f.fileIDs[3] {
		t.Error("analyzer saw the stamped window instead of the pending one")
	}
	if f.queued(t) {
		t.Error("the season stayed queued after its last window completed")
	}
}

// Windows that hit the deadline stamp nothing, while earlier windows keep theirs so the next sweep resumes there
func TestIntroWindowFailureLeavesEarlierWindowsStamped(t *testing.T) {
	f := newSeasonFixtureWith(t, 4)
	fake := &fakeAnalyzer{
		intros: map[uuid.UUID]float64{f.fileIDs[0]: 10, f.fileIDs[2]: 12},
		failAt: 2,
	}
	windows := partitionEpisodes(f.episodes(), 2)
	_, err := f.server.analyseSeasonWindows(f.seasonID, "show season 1", windows, map[uuid.UUID]bool{}, fake.analyze)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("analyse returned %v, want the deadline error", err)
	}
	if !f.stamped(t, f.fileIDs[0]) || !f.stamped(t, f.fileIDs[1]) {
		t.Error("the completed first window lost its stamps")
	}
	if f.stamped(t, f.fileIDs[2]) || f.stamped(t, f.fileIDs[3]) {
		t.Error("the failed window was stamped as analysed")
	}
	if got := f.segments(t, f.fileIDs[0])["intro"]; got != 10 {
		t.Errorf("first window intro start = %v, want 10", got)
	}
	if !f.queued(t) {
		t.Error("a season with a failed window left the queue")
	}
}

func TestIntroWindowStoreReplacesPriorRowsOfItsFilesOnly(t *testing.T) {
	f := newSeasonFixtureWith(t, 4)
	for _, id := range f.fileIDs {
		if err := f.server.storeSegment(f.server.db, id, "intro", &introdetect.Segment{Start: 5, End: 65, Source: "fingerprint"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.server.storeSegment(f.server.db, f.fileIDs[0], "outro", &introdetect.Segment{Start: 1100, End: 1200, Source: "fingerprint"}); err != nil {
		t.Fatal(err)
	}
	if err := f.server.storeSegment(f.server.db, f.fileIDs[1], "recap", &introdetect.Segment{Start: 0, End: 5, Source: "chapter"}); err != nil {
		t.Fatal(err)
	}

	fake := &fakeAnalyzer{intros: map[uuid.UUID]float64{f.fileIDs[0]: 20}}
	windows := partitionEpisodes(f.episodes(), 2)
	analysed := map[uuid.UUID]bool{f.fileIDs[2]: true, f.fileIDs[3]: true}
	if _, err := f.server.analyseSeasonWindows(f.seasonID, "show season 1", windows, analysed, fake.analyze); err != nil {
		t.Fatalf("analyse: %v", err)
	}

	first := f.segments(t, f.fileIDs[0])
	if len(first) != 1 || first["intro"] != 20 {
		t.Errorf("first file kept %v, want only the new intro at 20", first)
	}
	if got := f.segments(t, f.fileIDs[1]); len(got) != 0 {
		t.Errorf("second file kept %v after its window found nothing", got)
	}
	for _, id := range f.fileIDs[2:] {
		if got := f.segments(t, id); got["intro"] != 5 {
			t.Errorf("a file outside the window lost its rows, got %v", got)
		}
	}
}

func TestTrackTablesRefuseDuplicateStreamIndexes(t *testing.T) {
	f := newSeasonFixture(t)
	fileID := f.fileIDs[0]

	for _, table := range []string{"media_audio_tracks", "media_subtitle_tracks"} {
		if _, err := f.server.db.Exec(
			`INSERT INTO `+table+` (media_file_id, track_index, language) VALUES ($1, 0, 'eng')`, fileID); err != nil {
			t.Fatalf("%s first insert: %v", table, err)
		}
		if _, err := f.server.db.Exec(
			`INSERT INTO `+table+` (media_file_id, track_index, language) VALUES ($1, 0, 'ger')`, fileID); err == nil {
			t.Errorf("%s accepted a second row for the same stream index", table)
		}
		if _, err := f.server.db.Exec(
			`INSERT INTO `+table+` (media_file_id, track_index, language) VALUES ($1, 1, 'ger')`, fileID); err != nil {
			t.Errorf("%s refused a distinct stream index: %v", table, err)
		}
	}
}

// Accepts a container stream index and honors only one the file actually has
func TestAudioStreamResolutionByIndex(t *testing.T) {
	f := newSeasonFixture(t)
	fileID := f.fileIDs[0]
	if _, err := f.server.db.Exec(
		`INSERT INTO media_audio_tracks (media_file_id, track_index, language) VALUES ($1, 2, 'eng')`, fileID); err != nil {
		t.Fatalf("seed track: %v", err)
	}

	known := 2
	if got := f.server.resolveAudioStreamIndex(fileID, &known); got == nil || *got != 2 {
		t.Errorf("a stored index resolved to %v, want 2", got)
	}
	unknown := 5
	if got := f.server.resolveAudioStreamIndex(fileID, &unknown); got != nil {
		t.Errorf("an unknown index resolved to %v, want nil", got)
	}
	if got := f.server.resolveAudioStreamIndex(fileID, nil); got != nil {
		t.Errorf("an absent index resolved to %v, want nil", got)
	}
}

// The batched season form and the single-file form must agree on what each file carries
func TestSeasonTracksLoadInOneBatch(t *testing.T) {
	f := newSeasonFixture(t)
	first, second := f.fileIDs[0], f.fileIDs[1]
	seed := func(fileID uuid.UUID, index int, language string) {
		t.Helper()
		if _, err := f.server.db.Exec(
			`INSERT INTO media_audio_tracks (media_file_id, track_index, language) VALUES ($1, $2, $3)`,
			fileID, index, language); err != nil {
			t.Fatalf("seed audio: %v", err)
		}
		if _, err := f.server.db.Exec(
			`INSERT INTO media_subtitle_tracks (media_file_id, track_index, language) VALUES ($1, $2, $3)`,
			fileID, index, language); err != nil {
			t.Fatalf("seed subtitle: %v", err)
		}
	}
	seed(first, 0, "eng")
	seed(first, 1, "ger")
	seed(second, 0, "fra")

	audio, subs := f.server.loadTracksForFiles([]uuid.UUID{first, second})
	if len(audio[first]) != 2 || len(audio[second]) != 1 {
		t.Fatalf("audio per file = %d and %d, want 2 and 1", len(audio[first]), len(audio[second]))
	}
	if len(subs[first]) != 2 || len(subs[second]) != 1 {
		t.Fatalf("subtitles per file = %d and %d, want 2 and 1", len(subs[first]), len(subs[second]))
	}
	if got := audio[first][1].Language; got == nil || *got != "ger" {
		t.Errorf("second track of the first file = %v, want ger", got)
	}
	if got := audio[second][0].Language; got == nil || *got != "fra" {
		t.Errorf("the other file got %v, want fra", got)
	}

	oneAudio, oneSubs := f.server.loadMediaTracks(first)
	if len(oneAudio) != len(audio[first]) || len(oneSubs) != len(subs[first]) {
		t.Errorf("one file gave %d/%d tracks, the batch gave %d/%d",
			len(oneAudio), len(oneSubs), len(audio[first]), len(subs[first]))
	}

	// Seasons with no linked files must not build an empty IN clause
	emptyAudio, emptySubs := f.server.loadTracksForFiles(nil)
	if len(emptyAudio) != 0 || len(emptySubs) != 0 {
		t.Error("an empty file list returned tracks")
	}
}

func TestIntroWindowWriteFailurePreservesMarkersAndRetries(t *testing.T) {
	for _, fault := range []struct{ table, operation string }{
		{"media_segments", "DELETE"}, {"media_segments", "INSERT"}, {"media_files", "UPDATE"},
	} {
		t.Run(fault.table+"/"+fault.operation, func(t *testing.T) {
			f := newSeasonFixture(t)
			if err := f.server.storeSegment(f.server.db, f.fileIDs[0], "intro", &introdetect.Segment{Start: 5, End: 65, Source: "fingerprint"}); err != nil {
				t.Fatal(err)
			}
			restore := dbtest.FailWrites(t, f.server.db, fault.table, fault.operation)
			before := introDetectEpisodesMarked.Load()
			fake := &fakeAnalyzer{intros: map[uuid.UUID]float64{f.fileIDs[0]: 20}}
			windows := partitionEpisodes(f.episodes(), 2)
			marked, err := f.server.analyseSeasonWindows(f.seasonID, "test season", windows, nil, fake.analyze)
			if err == nil || marked != 0 {
				t.Errorf("rejected writes reported marked=%d, err=%v", marked, err)
			}
			if introDetectEpisodesMarked.Load() != before {
				t.Error("uncommitted markers counted as progress")
			}
			if got := f.segments(t, f.fileIDs[0])["intro"]; got != 5 {
				t.Errorf("old marker changed to %v", got)
			}
			for _, id := range f.fileIDs {
				if f.stamped(t, id) {
					t.Error("failed window stamped complete")
				}
			}
			restore()
			if _, err := f.server.analyseSeasonWindows(f.seasonID, "test season", windows, nil, fake.analyze); err != nil {
				t.Fatal(err)
			}
			if f.queued(t) {
				t.Error("successful retry stayed queued")
			}
			if got := f.segments(t, f.fileIDs[0])["intro"]; got != 20 {
				t.Errorf("retry marker = %v", got)
			}
		})
	}
}

func TestManualIntroRerunPreservesMarkersUntilAnalysisSucceeds(t *testing.T) {
	for _, rejectQueue := range []bool{false, true} {
		t.Run(fmt.Sprint("rejectQueue=", rejectQueue), func(t *testing.T) {
			f := newSeasonFixture(t)
			f.server.config = &config.Config{MediaPath: t.TempDir()}
			if err := f.server.storeSegment(f.server.db, f.fileIDs[0], "intro", &introdetect.Segment{Start: 5, End: 65, Source: "chapter"}); err != nil {
				t.Fatal(err)
			}
			if rejectQueue {
				dbtest.FailWrites(t, f.server.db, "media_files", "UPDATE")
			}
			var mediaID string
			if err := f.server.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, f.fileIDs[0]).Scan(&mediaID); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(response)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Params = gin.Params{{Key: "id", Value: mediaID}, {Key: "seasonNumber", Value: "1"}}
			f.server.detectSeasonIntrosHandler(c)
			want := http.StatusAccepted
			if rejectQueue {
				want = http.StatusInternalServerError
			}
			if response.Code != want {
				t.Errorf("status %d, want %d", response.Code, want)
			}
			deadline := time.Now().Add(2 * time.Second)
			for introDetectIsBusy(f.seasonID) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if introDetectIsBusy(f.seasonID) {
				t.Fatal("rerun did not release season")
			}
			if got := f.segments(t, f.fileIDs[0])["intro"]; got != 5 {
				t.Errorf("marker lost on unavailable files or rejected queue: %v", got)
			}
		})
	}
}

// Files an offline mount lost must not hold up the episodes beside them, and backing off keeps the sweep from re-reading them
func TestUnreachableEpisodeBacksOffWithoutFreezingItsSeason(t *testing.T) {
	f := newSeasonFixture(t)
	f.server.config = &config.Config{MediaPath: t.TempDir()}
	var reachablePath string
	if err := f.server.db.QueryRow(`SELECT file_path FROM media_files WHERE id = $1`, f.fileIDs[0]).Scan(&reachablePath); err != nil {
		t.Fatal(err)
	}
	absolute := filepath.Join(f.server.config.MediaPath, reachablePath)
	if err := os.MkdirAll(filepath.Dir(absolute), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absolute, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}

	eps, _, missing, err := f.server.loadSeasonEpisodesForDetect(f.seasonID)
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 1 || eps[0].MediaFileID != f.fileIDs[0] || len(missing) != 1 || missing[0] != f.fileIDs[1] {
		t.Fatalf("loaded %d episodes and %d missing files, want the reachable one and the lost one", len(eps), len(missing))
	}

	if _, err := f.server.detectSeasonIntros(f.seasonID, "show season 1"); err == nil {
		t.Fatal("analysing a file with no ffmpeg reported success")
	}
	for _, fileID := range f.fileIDs {
		var delayed bool
		if err := f.server.db.QueryRow(
			`SELECT retry_after > NOW() FROM intro_analysis_failures WHERE media_file_id = $1`, fileID).Scan(&delayed); err != nil || !delayed {
			t.Errorf("file %s carries no back-off after the season ran: %t, %v", fileID, delayed, err)
		}
		if f.stamped(t, fileID) {
			t.Errorf("file %s was stamped as analysed although nothing analysed it", fileID)
		}
	}
	if eps, _, _, err := f.server.loadSeasonEpisodesForDetect(f.seasonID); err != nil || len(eps) != 0 {
		t.Errorf("the backed-off season still offers %d episodes: %v", len(eps), err)
	}
}

func TestIntroFileFailureKeepsHealthyResultsAndBacksOffOnlyTheFailure(t *testing.T) {
	f := newSeasonFixture(t)
	results := []introdetect.Result{{MediaFileID: f.fileIDs[0], Complete: true, Intro: &introdetect.Segment{Start: 0, End: 60, Source: "chapter"}}, {MediaFileID: f.fileIDs[1], Failure: "temporary read error"}}
	if _, err := f.server.storeWindowResults(results, false); err != nil {
		t.Fatal(err)
	}
	if !f.stamped(t, f.fileIDs[0]) || f.stamped(t, f.fileIDs[1]) {
		t.Fatal("wrong completion stamps")
	}
	var delayed bool
	if err := f.server.db.QueryRow(`SELECT retry_after > NOW() FROM intro_analysis_failures WHERE media_file_id=$1`, f.fileIDs[1]).Scan(&delayed); err != nil || !delayed {
		t.Fatalf("failed file is not backed off: %t, %v", delayed, err)
	}
	f.server.config = &config.Config{MediaPath: t.TempDir()}
	for _, id := range f.fileIDs {
		var path string
		if err := f.server.db.QueryRow(`SELECT file_path FROM media_files WHERE id=$1`, id).Scan(&path); err != nil {
			t.Fatal(err)
		}
		absolute := filepath.Join(f.server.config.MediaPath, path)
		if err := os.MkdirAll(filepath.Dir(absolute), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(absolute, []byte("episode"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eps, _, _, err := f.server.loadSeasonEpisodesForDetect(f.seasonID)
	if err != nil || len(eps) != 1 || eps[0].MediaFileID != f.fileIDs[0] {
		t.Fatalf("backoff did not exclude only the failed file: %v, %v", eps, err)
	}
	if _, err := f.server.db.Exec(`UPDATE media_files SET mtime=1 WHERE id=$1`, f.fileIDs[1]); err != nil {
		t.Fatal(err)
	}
	eps, _, _, err = f.server.loadSeasonEpisodesForDetect(f.seasonID)
	if err != nil || len(eps) != 2 {
		t.Fatalf("changed file did not become retryable: %v, %v", eps, err)
	}
	if err := f.server.resetSeasonAnalysis(context.Background(), f.seasonID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.server.db.QueryRow(`SELECT COUNT(*) FROM intro_analysis_failures WHERE media_file_id=$1`, f.fileIDs[1]).Scan(&count); err != nil || count != 0 {
		t.Fatalf("manual retry kept backoff: %d, %v", count, err)
	}
}

func TestBusyIntroRerunPreservesCompletedAnalysis(t *testing.T) {
	f := newSeasonFixture(t)
	f.server.config = &config.Config{MediaPath: t.TempDir(), IntroDetectWorkers: 1}
	slots := f.server.introDetectSlot()
	for i := 0; i < cap(slots); i++ {
		slots <- struct{}{}
	}
	defer func() {
		for len(slots) > 0 {
			<-slots
		}
	}()
	if _, err := f.server.db.Exec(`UPDATE media_files SET segments_analysed_at = NOW() WHERE id = $1`, f.fileIDs[0]); err != nil {
		t.Fatal(err)
	}
	var mediaID string
	if err := f.server.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, f.fileIDs[0]).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Params = gin.Params{{Key: "id", Value: mediaID}, {Key: "seasonNumber", Value: "1"}}
	f.server.detectSeasonIntrosHandler(c)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want=503", response.Code)
	}
	var completed bool
	if err := f.server.db.QueryRow(`SELECT segments_analysed_at IS NOT NULL FROM media_files WHERE id = $1`, f.fileIDs[0]).Scan(&completed); err != nil {
		t.Fatal(err)
	}
	if !completed {
		t.Fatal("503 busy response cleared previously completed analysis without starting work")
	}
}
