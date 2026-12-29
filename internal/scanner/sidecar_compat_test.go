// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for episode ranges and add dates in NFO files of other tools

package scanner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func writeText(t *testing.T, root, rel, text string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func createdAt(t *testing.T, r *Scanner, table string, id uuid.UUID) time.Time {
	t.Helper()
	var created time.Time
	if err := r.deps.DB.QueryRow(`SELECT created_at FROM `+table+` WHERE id = $1`, id).Scan(&created); err != nil {
		t.Fatal(err)
	}
	return created.UTC()
}

// Jellyfin and Emby describe a file with several episodes as one document from a first to a last number
func TestAnEndNumberNamesEveryEpisodeOfItsDocument(t *testing.T) {
	cases := []struct {
		name     string
		doc      metadata.EpisodeNFOData
		filename string
		want     []int
	}{
		{"a range the filename does not spell out", metadata.EpisodeNFOData{Episode: "1", EpisodeEnd: "2"}, "Show.S01E01.mkv", []int{1, 2}},
		{"a range for a file without a number", metadata.EpisodeNFOData{Episode: "4", EpisodeEnd: "6"}, "Show.mkv", []int{4, 5, 6}},
		{"a filename that spells out more keeps its own range", metadata.EpisodeNFOData{Episode: "1", EpisodeEnd: "2"}, "Show.S01E01E02E03.mkv", []int{1, 2, 3}},
		{"an end before the start is no range", metadata.EpisodeNFOData{Episode: "5", EpisodeEnd: "3"}, "Show.S01E05.mkv", []int{5}},
		{"an end equal to the start is one episode", metadata.EpisodeNFOData{Episode: "5", EpisodeEnd: "5"}, "Show.S01E05.mkv", []int{5}},
		{"an end further off than a file reaches is ignored", metadata.EpisodeNFOData{Episode: "1", EpisodeEnd: "30"}, "Show.S01E01.mkv", []int{1}},
		{"text that is no number is ignored", metadata.EpisodeNFOData{Episode: "1", EpisodeEnd: "n/a"}, "Show.S01E01.mkv", []int{1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseEpisodeNumbers([]metadata.EpisodeNFOData{c.doc}, c.filename); !reflect.DeepEqual(got, c.want) {
				t.Errorf("episodes = %v, want %v", got, c.want)
			}
		})
	}
	metas := []metadata.EpisodeNFOData{{Title: "Both", Episode: "1", EpisodeEnd: "2"}, {Title: "Third", Episode: "3"}}
	for episode, want := range map[int]string{1: "Both", 2: "Both", 3: "Third"} {
		if doc := episodeDocFor(metas, episode); doc == nil || doc.Title != want {
			t.Errorf("episode %d takes %+v, want the document titled %q", episode, doc, want)
		}
	}
}

func TestTheAddDateOfASidecarOutlivesTheScanThatFindsIt(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "tv")
	r.deps.AssetURLFromPath = func(string, string) *string { return nil }
	r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
	seasonDir := filepath.Join(root, "tv/Show/Season 1")
	touch(t, root, "tv/Show/Season 1/Show - S01E01.mkv")
	writeText(t, root, "tv/Show/Season 1/Show - S01E01.nfo",
		"<episodedetails><title>Pilot</title><plot>It begins.</plot><episode>1</episode><dateadded>2019-03-04 21:15:09</dateadded></episodedetails>")
	writeText(t, root, "tv/Show/Season 1/season.nfo", "<season><title>The First</title><dateadded>2018-01-02 03:04:05</dateadded></season>")
	mediaID, seriesID := seedSeries(t, r, library, "Show", "tv/Show")

	seasonID, err := r.ensureTVSeason(library, seriesID, mediaID, 1, seasonDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := createdAt(t, r, "tv_seasons", seasonID), time.Date(2018, 1, 2, 3, 4, 5, 0, time.UTC); !got.Equal(want) {
		t.Errorf("season added at %v, want the %v its sidecar states", got, want)
	}
	if _, err := r.processTVEpisode(context.Background(), library, "Show", mediaID, seasonID, 1, filepath.Join(seasonDir, "Show - S01E01.mkv"), nil, jobLogger(func(string, string) {}), map[string]knownMediaFile{}, nil); err != nil {
		t.Fatal(err)
	}
	var episodeID uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT id FROM tv_episodes WHERE season_id = $1`, seasonID).Scan(&episodeID); err != nil {
		t.Fatal(err)
	}
	if got, want := createdAt(t, r, "tv_episodes", episodeID), time.Date(2019, 3, 4, 21, 15, 9, 0, time.UTC); !got.Equal(want) {
		t.Errorf("episode added at %v, want the %v its sidecar states", got, want)
	}
}

func TestReReadingLocalMetadataTakesTheAddDatesOfTheSidecars(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	touch(t, root, "movies/Heat (1995)/Heat (1995).mkv")
	writeText(t, root, "movies/Heat (1995)/Heat (1995).nfo", "<movie><title>Heat</title><dateadded>2019-03-04 21:15:09</dateadded></movie>")
	touch(t, root, "movies/Ronin (1998)/Ronin (1998).mkv")
	writeText(t, root, "movies/Ronin (1998)/movie.nfo", "<movie><title>Ronin</title><dateadded>2999-01-01 00:00:00</dateadded></movie>")
	touch(t, root, "movies/Plain/Plain.mkv")
	heat := insertMedia(t, r, library, "Heat", "movie", "movies/Heat (1995)/Heat (1995).mkv")
	ronin := insertMedia(t, r, library, "Ronin", "movie", "movies/Ronin (1998)/Ronin (1998).mkv")
	plain := insertMedia(t, r, library, "Plain", "movie", "movies/Plain/Plain.mkv")
	before := map[uuid.UUID]time.Time{ronin: createdAt(t, r, "media", ronin), plain: createdAt(t, r, "media", plain)}

	r.refreshLocalTitles(context.Background(), library, jobLogger(func(string, string) {}))

	if got, want := createdAt(t, r, "media", heat), time.Date(2019, 3, 4, 21, 15, 9, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Heat added at %v, want the %v its sidecar states", got, want)
	}
	for id, want := range before {
		if got := createdAt(t, r, "media", id); !got.Equal(want) {
			t.Errorf("a title without a usable add date moved from %v to %v", want, got)
		}
	}
}

func TestTheSidecarRewriteFollowsTheLibrarySetting(t *testing.T) {
	seed := func(t *testing.T, write bool) (*Scanner, *models.Library, string) {
		t.Helper()
		r, library, root := newFilesystemScanner(t, "movie")
		r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings { return models.MetadataSettings{WriteNFO: write} }
		r.deps.WriteEpisodeNFOFromDB = func(uuid.UUID) {}
		touch(t, root, "movies/Heat (1995)/Heat (1995).mkv")
		writeText(t, root, "movies/Heat (1995)/Heat (1995).nfo", `<movie><title>Old Title</title><set><name>Mann Collection</name></set></movie>`)
		touch(t, root, "movies/Ronin (1998)/Ronin (1998).mkv")
		heat := insertMedia(t, r, library, "Heat", "movie", "movies/Heat (1995)/Heat (1995).mkv")
		insertMedia(t, r, library, "Ronin", "movie", "movies/Ronin (1998)/Ronin (1998).mkv")
		if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 949, overview = 'Thieves.' WHERE id = $1`, heat); err != nil {
			t.Fatal(err)
		}
		return r, library, root
	}
	read := func(root, rel string) string {
		data, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		return string(data)
	}
	t.Run("a library that saves no sidecars is left alone", func(t *testing.T) {
		r, library, root := seed(t, false)
		if err := r.rewriteLibrarySidecars(context.Background(), library, jobLogger(func(string, string) {}), nil); err != nil {
			t.Fatal(err)
		}
		if text := read(root, "movies/Heat (1995)/Heat (1995).nfo"); !strings.Contains(text, "Old Title") {
			t.Errorf("the sidecar was rewritten:\n%s", text)
		}
		if text := read(root, "movies/Ronin (1998)/Ronin (1998).nfo"); text != "" {
			t.Errorf("a sidecar appeared:\n%s", text)
		}
	})
	t.Run("a library that saves them gets every sidecar from the catalog", func(t *testing.T) {
		r, library, root := seed(t, true)
		if err := r.rewriteLibrarySidecars(context.Background(), library, jobLogger(func(string, string) {}), nil); err != nil {
			t.Fatal(err)
		}
		heat := read(root, "movies/Heat (1995)/Heat (1995).nfo")
		for _, want := range []string{"<title>Heat</title>", "<plot>Thieves.</plot>", `<uniqueid type="tmdb" default="true">949</uniqueid>`, "<name>Mann Collection</name>"} {
			if !strings.Contains(heat, want) {
				t.Errorf("the rewritten sidecar lacks %s:\n%s", want, heat)
			}
		}
		if text := read(root, "movies/Ronin (1998)/Ronin (1998).nfo"); !strings.Contains(text, "<title>Ronin</title>") {
			t.Errorf("a title without a sidecar got none:\n%s", text)
		}
	})
}

func TestLocalRefreshReadsEditsAndProtectsExistingIdentity(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	file := "movie/Film (1995).mkv"
	id := insertMedia(t, r, library, "Wrong", "movie", file)
	touch(t, root, file)
	if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id=5, overview='Old', metadata_status='matched', poster_url='poster.jpg' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	for i, nfo := range []string{"<movie><title>Correct</title><plot>New</plot></movie>", "<movie><title>Conflict</title><tmdbid>11</tmdbid></movie>", "<movie><title>Locked</title></movie>"} {
		if i == 2 {
			if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_locked=TRUE WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
		}
		writeText(t, root, "movie/Film (1995).nfo", nfo)
		edited := time.Now().Add(time.Hour)
		if err := os.Chtimes(filepath.Join(root, "movie/Film (1995).nfo"), edited, edited); err != nil {
			t.Fatal(err)
		}
		if err := r.runIncrementalMetadataRefresh(t.Context(), library, jobLogger(func(string, string) {}), nil); err != nil {
			t.Fatal(err)
		}
		var valid bool
		if err := r.deps.DB.QueryRow(`SELECT title='Correct' AND overview='New' AND tmdb_id=5 AND metadata_status='matched' FROM media WHERE id=$1`, id).Scan(&valid); err != nil || !valid {
			t.Fatalf("unexpected NFO update at step %d: %v", i, err)
		}
	}
}

func TestLocalRefreshImportsASidecarOnlyWhenItIsNewerThanTheRow(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	const file = "movie/Film (1995).mkv"
	nfo := filepath.Join(root, "movie/Film (1995).nfo")
	touch(t, root, file)
	writeText(t, root, "movie/Film (1995).nfo", "<movie><title>From the file</title><plot>File plot</plot><dateadded>2019-03-04 21:15:09</dateadded></movie>")
	id := insertMedia(t, r, library, "Edited here", "movie", file)
	title := func() string {
		t.Helper()
		var got string
		if err := r.deps.DB.QueryRow(`SELECT title FROM media WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	refresh := func(nfoTime time.Time) {
		t.Helper()
		if err := os.Chtimes(nfo, nfoTime, nfoTime); err != nil {
			t.Fatal(err)
		}
		r.refreshLocalTitles(t.Context(), library, jobLogger(func(string, string) {}))
	}

	refresh(time.Now().Add(-time.Hour))
	if got := title(); got != "Edited here" {
		t.Fatalf("an older sidecar overwrote the title with %q", got)
	}
	if got, want := createdAt(t, r, "media", id), time.Date(2019, 3, 4, 21, 15, 9, 0, time.UTC); !got.Equal(want) {
		t.Errorf("added at %v, want the %v the older sidecar still states", got, want)
	}

	refresh(time.Now().Add(time.Hour))
	if got := title(); got != "From the file" {
		t.Fatalf("title %q, want the one of the sidecar edited after the row", got)
	}
}

func TestLocalRefreshTakesLocalArtworkOnlyWhenItIsNewerThanTheRow(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	const file = "movie/Film (1995)/Film (1995).mkv"
	poster := filepath.Join(root, "movie/Film (1995)/poster.jpg")
	touch(t, root, file)
	touch(t, root, "movie/Film (1995)/poster.jpg")
	id := insertMedia(t, r, library, "Film", "movie", file)
	r.deps.AssetURLFromPath = func(_, path string) *string { return &path }
	if _, err := r.deps.DB.Exec(`UPDATE media SET poster_url = 'picked-by-a-provider.jpg' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	stored := func() string {
		t.Helper()
		var got string
		if err := r.deps.DB.QueryRow(`SELECT poster_url FROM media WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, tc := range []struct {
		name    string
		at      time.Time
		changed bool
	}{
		{"an image older than the row stays out", time.Now().Add(-time.Hour), false},
		{"an image added after the row comes in", time.Now().Add(time.Hour), true},
	} {
		if err := os.Chtimes(poster, tc.at, tc.at); err != nil {
			t.Fatal(err)
		}
		r.refreshLocalTitles(t.Context(), library, jobLogger(func(string, string) {}))
		if got := stored(); (got != "picked-by-a-provider.jpg") != tc.changed {
			t.Fatalf("%s: poster is %q", tc.name, got)
		}
	}
}

type rematchProvider struct {
	queries []string
	found   bool
}

func (*rematchProvider) ProviderID() string                 { return "test-rematch" }
func (*rematchProvider) SupportsMediaType(kind string) bool { return kind == "movie" }
func (p *rematchProvider) Search(title string, year *int, _ string) ([]metadata.SearchResult, error) {
	p.queries = append(p.queries, title)
	if p.found && year != nil && *year == 1995 {
		return []metadata.SearchResult{{Title: "Correct Name", ID: "new"}}, nil
	}
	return nil, nil
}
func (*rematchProvider) MovieDetails(string) (*metadata.MovieDetails, error) {
	return &metadata.MovieDetails{TitleDetails: metadata.TitleDetails{Title: "Correct Name", TMDBID: "55"}}, nil
}
func (*rematchProvider) TVDetails(string) (*metadata.TVDetails, error) { return nil, nil }

func TestReidentifyUsesOriginalNameAndPreservesUnresolvedMatches(t *testing.T) {
	r, lib, root := newFilesystemScanner(t, "movie")
	provider := &rematchProvider{}
	metadata.RegisterExternalProvider(provider)
	t.Cleanup(func() { metadata.UnregisterExternalProvider(provider.ProviderID()) })
	r.deps.LoadLibrary = func(uuid.UUID) (*models.Library, error) { return lib, nil }
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{provider.ProviderID()}}
	}
	const path = "films/Correct Name (1995)/Correct Name (1995).mkv"
	touch(t, root, path)
	id := insertMedia(t, r, lib, "Wrong", "movie", path)
	if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id=44,overview='Old',metadata_status='matched' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	job := &models.LibraryJob{LibraryID: lib.ID, Payload: map[string]any{"mode": "reset", "reidentify": true}}
	for _, found := range []bool{false, true} {
		provider.found = found
		if err := r.runMetadataRefreshJob(t.Context(), job, jobLogger(func(string, string) {}), nil); err != nil {
			t.Fatal(err)
		}
		var title, grade string
		var tmdb int
		if err := r.deps.DB.QueryRow(`SELECT title,metadata_status,tmdb_id FROM media WHERE id=$1`, id).Scan(&title, &grade, &tmdb); err != nil {
			t.Fatal(err)
		}
		if !found && (title != "Wrong" || grade != "matched" || tmdb != 44) || found && (title != "Correct Name" || grade != "partial" || tmdb != 55) {
			t.Fatalf("found %v, title %s, grade %s, id %d, searches %q", found, title, grade, tmdb, provider.queries)
		}
	}
	for _, query := range provider.queries {
		if query != "Correct Name" {
			t.Fatalf("searched %q", query)
		}
	}
}

type sameNameProvider struct{}

func (sameNameProvider) ProviderID() string                 { return "test-same-name" }
func (sameNameProvider) SupportsMediaType(kind string) bool { return kind == "movie" }
func (sameNameProvider) Search(string, *int, string) ([]metadata.SearchResult, error) {
	return []metadata.SearchResult{{Title: "Dune", ID: "first"}, {Title: "Dune", ID: "second"}}, nil
}
func (sameNameProvider) MovieDetails(id string) (*metadata.MovieDetails, error) {
	tmdb := map[string]string{"first": "841", "second": "438631"}[id]
	return &metadata.MovieDetails{TitleDetails: metadata.TitleDetails{Title: "Dune", TMDBID: tmdb}}, nil
}
func (sameNameProvider) TVDetails(string) (*metadata.TVDetails, error) { return nil, nil }

func TestAScanTakesTheFirstOfTwoSameNamedResultsUnlessStrict(t *testing.T) {
	provider := sameNameProvider{}
	metadata.RegisterExternalProvider(provider)
	t.Cleanup(func() { metadata.UnregisterExternalProvider(provider.ProviderID()) })
	for _, tc := range []struct {
		strictness string
		want       int64
	}{
		{"normal", 841},
		{"strict", 0},
	} {
		t.Run(tc.strictness, func(t *testing.T) {
			r, lib, root := newFilesystemScanner(t, "movie")
			r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
				return models.MetadataSettings{ProviderPriority: []string{provider.ProviderID()}, MatchStrictness: tc.strictness}
			}
			const path = "films/Dune/Dune.mkv"
			touch(t, root, path)
			id := insertMedia(t, r, lib, "Dune", "movie", path)
			_ = r.FetchAndApplyMovieMetadata(t.Context(), lib, id, filepath.Join(root, path), "Dune", true, false)
			var tmdb sql.NullInt64
			if err := r.deps.DB.QueryRow(`SELECT tmdb_id FROM media WHERE id = $1`, id).Scan(&tmdb); err != nil {
				t.Fatal(err)
			}
			if tmdb.Int64 != tc.want {
				t.Fatalf("stored tmdb id %d, want %d", tmdb.Int64, tc.want)
			}
		})
	}
}
