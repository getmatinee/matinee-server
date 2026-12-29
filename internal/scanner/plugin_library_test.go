// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests what a plugin library keeps between two syncs, the numbers of its episodes, the watch states and whatever an admin chose

package scanner

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/google/uuid"
)

// Refuse makes the server answer every picture with an error, and pictures counts the ones it sent
type pluginFixture struct {
	*Scanner
	t        *testing.T
	library  uuid.UUID
	square   bool
	refuse   atomic.Bool
	pictures atomic.Int32
}

func newPluginFixture(t *testing.T) *pluginFixture {
	t.Helper()
	r, _ := newTestScanner(t, "movie")
	f := &pluginFixture{Scanner: r, t: t}
	var square bytes.Buffer
	if err := jpeg.Encode(&square, image.NewRGBA(image.Rect(0, 0, 300, 300)), nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Header.Get("Authorization") != "Token right":
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(req.URL.Path, ".vtt"):
			_, _ = w.Write([]byte("WEBVTT\n"))
		case f.refuse.Load():
			w.WriteHeader(http.StatusBadGateway)
		default:
			f.pictures.Add(1)
			_, _ = w.Write(square.Bytes())
		}
	}))
	t.Cleanup(server.Close)
	r.deps.Config.MetadataCachePath = t.TempDir()
	remotemedia.Configure(filepath.Join(r.deps.Config.MetadataCachePath, "remote"))
	remotemedia.Register("tube/home", remotemedia.Source{BaseURL: server.URL, Headers: map[string]string{"Authorization": "Token right"}, Client: server.Client()})
	t.Cleanup(func() {
		remotemedia.Unregister("tube/home")
		remotemedia.Configure("")
	})
	r.deps.RelativeFromMediaRoot = func(path string) string { return mediapath.Relative(testMediaRoot, path) }
	r.deps.AssetURLFromPath = func(_, candidate string) *string { return &candidate }
	r.deps.LoadLibrary = func(id uuid.UUID) (*models.Library, error) {
		return &models.Library{ID: id, Name: "Videos", LibraryType: "tv", PluginID: "tube", PluginKey: "home", SquarePosters: f.square}, nil
	}
	r.deps.CurrentScannerSettings = func() models.ScannerSettings { return models.ScannerSettings{} }
	r.deps.BroadcastJobByID, r.deps.NotifySchedules = func(uuid.UUID) {}, func() {}
	id, created, err := r.OpenPluginLibrary(context.Background(), "tube", plugins.LibrarySpec{Key: "home", Name: "Videos"})
	if err != nil || !created {
		t.Fatalf("open: created=%v err=%v", created, err)
	}
	f.library = id
	return f
}

func video(id, date string) plugins.LibraryEpisode {
	season := 0
	_, _ = fmt.Sscanf(date, "%d-", &season)
	return plugins.LibraryEpisode{
		ID: id, Season: season, Title: "Video " + id, Overview: "About " + id, Date: date, Added: 1700000000, Version: 1700000000, Duration: 61,
		URL: "/media/" + id + ".mp4", File: "channel/" + id + ".mp4", Size: 1000, Image: "/thumb/" + id + ".jpg",
		VideoCodec: "vp9", Width: 1920, Height: 1080, Audio: []plugins.LibraryAudio{{Index: 1, Codec: "aac"}},
	}
}

func (f *pluginFixture) put(series string, videos ...plugins.LibraryEpisode) plugins.LibraryChanges {
	f.t.Helper()
	changes, err := f.StorePluginEpisodes(context.Background(), f.library, "tube/home", plugins.LibraryBatch{
		Series:   plugins.LibrarySeries{ID: series, Title: "Channel " + series, Overview: "All about it", Poster: "/art/" + series + ".jpg", Backdrop: "/art/" + series + "-wide.jpg"},
		Episodes: videos,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return changes
}

// Season and number of every video, such as 2023x1
func (f *pluginFixture) numbers() map[string]string {
	f.t.Helper()
	rows, err := f.deps.DB.Query(`
		SELECT mf.file_path, s.season_number, te.episode_number FROM tv_episodes te
		JOIN tv_seasons s ON s.id = te.season_id JOIN media_files mf ON mf.id = te.media_file_id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var path string
		var season, number int
		if err := rows.Scan(&path, &season, &number); err != nil {
			f.t.Fatal(err)
		}
		out[pointerID(path)] = fmt.Sprintf("%dx%d", season, number)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *pluginFixture) expect(want map[string]string) {
	f.t.Helper()
	if got := f.numbers(); !reflect.DeepEqual(got, want) {
		f.t.Errorf("episodes are %v, want %v", got, want)
	}
}

func (f *pluginFixture) one(query string, args ...any) string {
	f.t.Helper()
	var value string
	if err := f.deps.DB.QueryRow(query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return value
}

func TestVideosBecomeEpisodesNumberedByDateWithinTheYear(t *testing.T) {
	f := newPluginFixture(t)
	withText := video("bbb", "2023-05-02")
	withText.Subtitles = []plugins.LibrarySubtitle{{Language: "de", URL: "/sub/bbb.vtt"}, {Language: "../x", URL: "/sub/evil.vtt"}}
	changes := f.put("one", video("ccc", "2024-01-01"), withText, video("aaa", "2023-05-01"))
	if changes.Added != 3 || changes.Replaced != 0 {
		t.Errorf("changes = %+v, want three added", changes)
	}
	f.expect(map[string]string{"aaa": "2023x1", "bbb": "2023x2", "ccc": "2024x1"})
	if got := f.one(`SELECT metadata_status || ' ' || trailers FROM media WHERE library_id = $1 AND cast_synced_at IS NOT NULL`, f.library); got != "matched {}" {
		t.Errorf("the series is %q, so a provider sweep would touch it", got)
	}
	if got := f.one(`SELECT COUNT(*) FROM media_files WHERE segments_analysed_at IS NULL`); got != "0" {
		t.Errorf("%s videos wait for intro detection", got)
	}
	if got := f.one(`SELECT total_seasons || ' ' || total_episodes FROM tv_series`); got != "2 3" {
		t.Errorf("series totals are %s", got)
	}
	if got := f.one(`SELECT source_path FROM media_subtitle_tracks`); !strings.HasSuffix(got, "bbb.de.vtt") || !remotemedia.Holds(got) {
		t.Errorf("the subtitle lies at %s", got)
	}
	poster := f.one(`SELECT poster_url FROM media WHERE library_id = $1`, f.library)
	file, err := os.Open(poster)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if shape, _, err := image.DecodeConfig(file); err != nil || shape.Width*3 != shape.Height*2 {
		t.Errorf("the square channel picture became %dx%d, err %v", shape.Width, shape.Height, err)
	}
}

func TestVideosInTheFolderAreCountedApart(t *testing.T) {
	f := newPluginFixture(t)
	source, _ := remotemedia.SourceNamed("tube/home")
	source.Folder = t.TempDir()
	remotemedia.Register("tube/home", source)
	if err := os.MkdirAll(filepath.Join(source.Folder, "channel"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int{"aaa": 1000, "bbb": 999} {
		if err := os.WriteFile(filepath.Join(source.Folder, "channel", name+".mp4"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if changes := f.put("one", video("aaa", "2023-05-01"), video("bbb", "2023-05-02"), video("ccc", "2023-05-03")); changes.Local != 1 {
		t.Errorf("%d videos are read from the folder, want only the one with the right size", changes.Local)
	}
}

func TestTheSameAnswerChangesNothing(t *testing.T) {
	f := newPluginFixture(t)
	videos := []plugins.LibraryEpisode{video("aaa", "2023-05-01"), video("bbb", "2023-05-02")}
	f.put("one", videos...)
	stamps := `SELECT MAX(te.updated_at) || ' ' || MAX(m.updated_at) FROM tv_episodes te, media m`
	before, fetched := f.one(stamps), f.pictures.Load()
	if changes := f.put("one", videos...); changes != (plugins.LibraryChanges{}) {
		t.Errorf("changes = %+v", changes)
	}
	if after := f.one(stamps); after != before {
		t.Errorf("rows were written again, %s became %s", before, after)
	}
	if f.pictures.Load() != fetched {
		t.Errorf("%d pictures were fetched again", f.pictures.Load()-fetched)
	}
}

func TestAnOlderVideoMovesTheNumbersAndNoWatchState(t *testing.T) {
	f := newPluginFixture(t)
	f.put("one", video("bbb", "2023-05-02"), video("ddd", "2023-05-04"))
	user, watched := uuid.New(), f.one(`SELECT CAST(media_file_id AS TEXT) FROM tv_episodes WHERE title = 'Video bbb'`)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO users (id, username, email, password_hash) VALUES ($1, 'viewer', 'viewer@example.test', 'x')`, []any{user}},
		{`INSERT INTO playback_state (user_id, media_file_id, watched) VALUES ($1, $2, TRUE)`, []any{user, watched}},
	} {
		if _, err := f.deps.DB.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	f.put("one", video("aaa", "2023-01-01"), video("ccc", "2023-05-03"), video("eee", "2023-05-05"))
	f.expect(map[string]string{"aaa": "2023x1", "bbb": "2023x2", "ccc": "2023x3", "ddd": "2023x4", "eee": "2023x5"})
	if got := f.one(`SELECT te.title FROM playback_state ps JOIN tv_episodes te ON te.media_file_id = ps.media_file_id WHERE ps.watched`); got != "Video bbb" {
		t.Errorf("the watch state moved to %s", got)
	}
}

func TestADeletedVideoGoesWithoutMovingTheOthers(t *testing.T) {
	f := newPluginFixture(t)
	f.put("one", video("aaa", "2023-05-01"), video("bbb", "2023-05-02"), video("ccc", "2023-05-03"))
	f.put("two", video("zzz", "2020-01-01"))
	other := insertMedia(t, f.Scanner, &models.Library{ID: uuid.MustParse(f.one(`SELECT CAST(id AS TEXT) FROM libraries WHERE plugin_id IS NULL`))}, "A film", "movie", "movies/bbb.mkv")
	changes, err := f.PrunePluginEpisodes(context.Background(), f.library, []string{"aaa", "ccc"})
	if err != nil || changes.Removed != 2 {
		t.Fatalf("removed %d, err %v", changes.Removed, err)
	}
	f.expect(map[string]string{"aaa": "2023x1", "ccc": "2023x3"})
	if got := f.one(`SELECT COUNT(*) FROM media WHERE library_id = $1`, f.library); got != "1" {
		t.Errorf("%s series are left, and the emptied one should be gone", got)
	}
	if got := f.one(`SELECT COUNT(*) FROM media WHERE id = $1`, other); got != "1" {
		t.Error("a film of another library was removed")
	}
	for _, path := range []string{"one/bbb.mp4", "two"} {
		if _, err := os.Stat(filepath.Join(remotemedia.Root(), f.library.String(), path)); !os.IsNotExist(err) {
			t.Errorf("%s stayed behind", path)
		}
	}
	f.put("one", video("aaa", "2023-05-01"), video("ccc", "2023-05-03"), video("ddd", "2023-05-04"))
	f.expect(map[string]string{"aaa": "2023x1", "ccc": "2023x3", "ddd": "2023x4"})
}

func TestChangesOfAVideoReachItsRow(t *testing.T) {
	f := newPluginFixture(t)
	f.put("one", video("aaa", "2023-05-01"), video("bbb", "2023-05-02"))
	id := f.one(`SELECT CAST(media_file_id AS TEXT) FROM tv_episodes WHERE title = 'Video aaa'`)
	better := video("aaa", "2022-12-31")
	better.Title, better.Size, better.Version, better.Height = "Renamed", 5000, 1700009999, 2160
	if changes := f.put("one", better, video("bbb", "2023-05-02")); changes.Replaced != 1 || changes.Added != 0 {
		t.Errorf("changes = %+v, want one replaced", changes)
	}
	f.expect(map[string]string{"aaa": "2022x1", "bbb": "2023x2"})
	if got := f.one(`SELECT te.title || ' ' || mf.height || ' ' || mf.file_size FROM media_files mf JOIN tv_episodes te ON te.media_file_id = mf.id WHERE mf.id = $1`, id); got != "Renamed 2160 5000" {
		t.Errorf("the row says %q", got)
	}
}

func TestArtworkAnAdminChoseStays(t *testing.T) {
	f := newPluginFixture(t)
	f.put("one", video("aaa", "2023-05-01"))
	if _, err := f.deps.DB.Exec(`UPDATE media SET poster_url = 'chosen', poster_chosen = TRUE WHERE library_id = $1`, f.library); err != nil {
		t.Fatal(err)
	}
	f.put("one", video("aaa", "2023-05-01"))
	if got := f.one(`SELECT poster_url FROM media WHERE library_id = $1`, f.library); got != "chosen" {
		t.Errorf("the poster is %q", got)
	}
}

func TestTextsAnAdminWroteStayWhileNewVideosArrive(t *testing.T) {
	f := newPluginFixture(t)
	f.put("one", video("aaa", "2023-05-01"))
	for _, statement := range []string{`UPDATE media SET title = 'My name', metadata_locked = TRUE, poster_url = NULL WHERE title = 'Channel one'`, `UPDATE tv_episodes SET title = 'My title'`} {
		if _, err := f.deps.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	f.put("one", video("aaa", "2023-05-03"), video("bbb", "2023-05-02"))
	f.expect(map[string]string{"bbb": "2023x1", "aaa": "2023x2"})
	if got := f.one(`SELECT m.title || ', ' || te.title FROM tv_episodes te JOIN media_files mf ON mf.id = te.media_file_id JOIN media m ON m.id = mf.media_id WHERE te.episode_number = 2`); got != "My name, My title" {
		t.Errorf("the texts are %q", got)
	}
}

func TestAPictureThatFailedComesWithTheNextSync(t *testing.T) {
	f := newPluginFixture(t)
	f.refuse.Store(true)
	f.put("one", video("aaa", "2023-05-01"))
	still := `SELECT COALESCE(still_url, 'none') FROM tv_episodes`
	if got := f.one(still); got != "none" {
		t.Fatalf("the still is %q", got)
	}
	f.refuse.Store(false)
	f.put("one", video("aaa", "2023-05-01"))
	if got := f.one(still); got == "none" {
		t.Error("the picture is still missing")
	}
}

func TestReopeningKeepsTheLibraryAndTakesTheNewName(t *testing.T) {
	f := newPluginFixture(t)
	id, created, err := f.OpenPluginLibrary(context.Background(), "tube", plugins.LibrarySpec{Key: "home", Name: "Clips"})
	if err != nil || created || id != f.library {
		t.Errorf("id=%s created=%v err=%v", id, created, err)
	}
	if got := f.one(`SELECT name || ' ' || library_type FROM libraries WHERE id = $1`, id); got != "Clips tv" {
		t.Errorf("the library is %q", got)
	}
}

func TestAnUpdatedPluginTurnsTheOrderOfItsOpenLibrary(t *testing.T) {
	f := newPluginFixture(t)
	for _, tc := range []struct {
		key    string
		newest bool
	}{{"home", true}, {"home", false}, {"other", true}} {
		id, _, err := f.OpenPluginLibrary(context.Background(), "tube", plugins.LibrarySpec{Key: tc.key, Name: "Videos", NewestFirst: tc.newest})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.one(`SELECT CASE WHEN newest_first THEN 'newest' ELSE 'oldest' END FROM libraries WHERE id = $1`, id); (got == "newest") != tc.newest {
			t.Errorf("%s with newestFirst=%v lists the %s first", tc.key, tc.newest, got)
		}
	}
}

func TestAPosterKeepsItsShapeOnlyInALibraryOfSquareCovers(t *testing.T) {
	for _, tc := range []struct {
		square bool
		want   image.Point
	}{{true, image.Pt(300, 300)}, {false, image.Pt(600, 900)}} {
		f := newPluginFixture(t)
		if _, _, err := f.OpenPluginLibrary(context.Background(), "tube", plugins.LibrarySpec{Key: "home", Name: "Videos", Square: tc.square}); err != nil {
			t.Fatal(err)
		}
		if got := f.one(`SELECT CASE WHEN square_posters THEN 'square' ELSE 'upright' END FROM libraries WHERE id = $1`, f.library); (got == "square") != tc.square {
			t.Errorf("square=%v is stored as %s", tc.square, got)
		}
		f.square = tc.square
		f.put("one", video("aaa", "2023-05-01"))
		file, err := os.Open(f.one(`SELECT poster_url FROM media WHERE library_id = $1`, f.library))
		if err != nil {
			t.Fatal(err)
		}
		picture, _, err := image.DecodeConfig(file)
		_ = file.Close()
		if err != nil || image.Pt(picture.Width, picture.Height) != tc.want {
			t.Errorf("square=%v gives %dx%d, want %v, err=%v", tc.square, picture.Width, picture.Height, tc.want, err)
		}
	}
}

func TestABackgroundSyncHonoursTheChangeDetectionSwitch(t *testing.T) {
	f := newPluginFixture(t)
	if _, err := f.deps.DB.Exec(`UPDATE libraries SET advanced_settings = '{"change_detection":false}' WHERE id = $1`, f.library); err != nil {
		t.Fatal(err)
	}
	if queued, err := f.RequestPluginSync(context.Background(), f.library, false); err != nil || queued {
		t.Errorf("a background sync was queued, err %v", err)
	}
	if queued, err := f.RequestPluginSync(context.Background(), f.library, true); err != nil || !queued {
		t.Errorf("a sync somebody asked for was not queued, err %v", err)
	}
}
