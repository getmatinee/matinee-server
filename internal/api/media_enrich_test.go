// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests library policy and cancellation across immediate and scheduled enrichment

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

type enrichmentTransport func(*http.Request) (*http.Response, error)

func (f enrichmentTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func interceptEnrichment(t *testing.T, f enrichmentTransport) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestEnrichmentRespectsLibraryPolicy(t *testing.T) {
	for _, policy := range []string{`{"lookups_enabled":false}`, `{"provider_priority":["local"]}`, `{"provider_priority":["omdb"]}`} {
		t.Run(policy, func(t *testing.T) {
			f := newCastFixture(t, "test-key")
			f.exec(`UPDATE libraries SET metadata_settings = $2 WHERE id = $1`, f.libraryID, policy)
			var calls atomic.Int32
			interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("unexpected provider call")
			})
			for _, storedID := range []*int{nil, new(603)} {
				id := f.insertMovie(t, "Local NFO", storedID)
				f.exec(`UPDATE media SET imdb_id = 'tt0113277' WHERE id = $1`, id)
				if err := f.server.enrichMatchedMedia(context.Background(), id); err != nil {
					t.Fatal(err)
				}
				if synced, syncErr := f.syncState(t, id); synced.Valid || syncErr.Valid {
					t.Fatal("disabled enrichment changed cast state")
				}
				var cert sql.NullString
				if err := f.db.QueryRow(`SELECT certification FROM media WHERE id = $1`, id).Scan(&cert); err != nil || cert.Valid {
					t.Fatalf("certification changed: %v, %v", cert, err)
				}
			}
			if f.server.sweepMissingCast(false) != 0 || f.server.sweepMissingCertifications() != 0 {
				t.Fatal("a disabled library was swept")
			}
			if _, _, err := f.server.tmdbForMedia(context.Background(), f.libraryID.String()); !errors.Is(err, errEnrichmentDisabled) {
				t.Fatalf("extended metadata policy = %v", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("%d remote calls with enrichment disabled", calls.Load())
			}
		})
	}
}

func TestLocalNFOMatchDoesNotBypassDisabledLookups(t *testing.T) {
	f := newCastFixture(t, "test-key")
	f.exec(`UPDATE libraries SET metadata_settings = '{"lookups_enabled":false}' WHERE id = $1`, f.libraryID)
	root := t.TempDir()
	f.server.config = &config.Config{MediaPath: root, MetadataCachePath: root}
	path := filepath.Join(root, "Local.mkv")
	if err := os.WriteFile(filepath.Join(root, "Local.nfo"), []byte(`<movie><title>Local title</title><plot>Local plot</plot><tmdbid>603</tmdbid><imdbid>tt0113277</imdbid></movie>`), 0o600); err != nil {
		t.Fatal(err)
	}
	id := f.insertMovie(t, "Unmatched", nil)
	library, err := f.server.loadLibrary(f.libraryID)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected provider call")
	})
	r := scanner.New(scanner.Deps{
		DB: f.db, Config: f.server.config, LogDebug: t.Logf,
		MetadataSettingsForLibrary: f.server.metadataSettingsForLibrary,
		NewMetadataApplyContext:    f.server.newMetadataApplyContext,
		EnrichMatchedMedia:         f.server.enrichMatchedMedia,
	})
	t.Cleanup(func() { r.Stop() })
	if err := r.FetchAndApplyMovieMetadata(context.Background(), library, id, path, "Unmatched", false, false); err != nil {
		t.Fatal(err)
	}
	var title string
	var tmdbID int
	if err := f.db.QueryRow(`SELECT title, tmdb_id FROM media WHERE id = $1`, id).Scan(&title, &tmdbID); err != nil {
		t.Fatal(err)
	}
	if title != "Local title" || tmdbID != 603 || calls.Load() != 0 {
		t.Fatalf("local match = %s, %d, remote calls=%d", title, tmdbID, calls.Load())
	}
}

func TestDisabledLibrariesDoNotStarveEnrichment(t *testing.T) {
	f := newCastFixture(t, "test-key")
	f.exec(`UPDATE libraries SET language = 'de-CH' WHERE id = $1`, f.libraryID)
	id := f.insertMovie(t, "Eligible", new(603))
	blocked := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type, metadata_settings) VALUES ($1, 'Offline', 'movie', '{"lookups_enabled":false}')`, blocked)
	for range castSweepBatch + 1 {
		f.exec(`INSERT INTO media (library_id, title, media_type, tmdb_id, created_at) VALUES ($1, 'Offline', 'movie', 1, NOW() + INTERVAL '1 day')`, blocked)
	}
	var calls atomic.Int32
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if !strings.Contains(req.URL.Path, "/603") {
			t.Errorf("disabled item fetched: %s", req.URL.Path)
		}
		if !strings.HasSuffix(req.URL.Path, "/release_dates") && req.URL.Query().Get("language") != "de-CH" {
			t.Errorf("library language lost: %s", req.URL.RawQuery)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	if n := f.server.sweepMissingCast(false); n != 1 {
		t.Fatalf("cast sweep processed %d, want 1", n)
	}
	if n := f.server.sweepMissingCertifications(); n != 1 {
		t.Fatalf("certification sweep processed %d, want 1", n)
	}
	if synced, syncErr := f.syncState(t, id); !synced.Valid || syncErr.Valid || calls.Load() < 2 {
		t.Fatalf("eligible item was not enriched: %v, %v, calls=%d", synced, syncErr, calls.Load())
	}
}

// Titles without a trailer never gain one from a second request, so an unmarked one would cost a request in every sweep
func TestTheSweepAsksASyncedTitleForItsTrailerOnce(t *testing.T) {
	f := newCastFixture(t, "test-key")
	none := f.insertMovie(t, "No Trailer", new(603))
	linked := f.insertMovie(t, "With Trailer", new(604))
	f.exec(`UPDATE media SET cast_synced_at = NOW() WHERE id IN ($1, $2)`, none, linked)
	var calls atomic.Int32
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		body := `{}`
		if strings.Contains(req.URL.Path, "/604") {
			body = `{"videos": {"results": [{"key": "abc", "site": "YouTube", "type": "Trailer", "iso_639_1": "de"}]}}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	trailers := func(id uuid.UUID) string {
		t.Helper()
		var column sql.NullString
		if err := f.db.QueryRow(`SELECT trailers FROM media WHERE id = $1`, id).Scan(&column); err != nil {
			t.Fatal(err)
		}
		return column.String
	}

	settings := f.server.storedMetadataSettings()
	settings.OnlineTrailers = new(false)
	f.server.metadataSettings.set(settings)
	if n := f.server.sweepMissingCast(false); n != 0 || calls.Load() != 0 {
		t.Fatalf("with trailers off the sweep processed %d titles in %d requests, want none", n, calls.Load())
	}

	settings.OnlineTrailers = nil
	f.server.metadataSettings.set(settings)
	if n := f.server.sweepMissingCast(false); n != 2 {
		t.Fatalf("the sweep processed %d titles, want both asked for their trailer", n)
	}
	if got := trailers(none); got != "{}" {
		t.Errorf("a title without a trailer stores %q, want it marked as asked", got)
	}
	if got := trailers(linked); got != `{"de":"https://www.youtube.com/watch?v=abc"}` {
		t.Errorf("a title with a trailer stores %q", got)
	}
	asked := calls.Load()
	if n := f.server.sweepMissingCast(false); n != 0 || calls.Load() != asked {
		t.Errorf("a second sweep processed %d titles in %d more requests, want none", n, calls.Load()-asked)
	}
}

// The lock guards what an admin curated, and the trailer is nothing an admin can edit
func TestALockedTitleGetsItsTrailerAndNothingElse(t *testing.T) {
	f := newCastFixture(t, "test-key")
	id := f.insertMovie(t, "Locked", new(605))
	f.exec(`UPDATE media SET metadata_locked = TRUE, tagline = 'Curated' WHERE id = $1`, id)
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		body := `{"tagline": "From TMDB", "homepage": "https://example.org",
			"credits": {"cast": [{"id": 7, "name": "Actor", "character": "Role", "order": 0}]},
			"videos": {"results": [{"key": "abc", "site": "YouTube", "type": "Trailer", "iso_639_1": "en"}]}}`
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if n := f.server.sweepMissingCast(false); n != 1 {
		t.Fatalf("the sweep processed %d titles, want the locked one asked for its trailer", n)
	}
	var tagline, trailers, link string
	var homepage sql.NullString
	var credits int
	if err := f.db.QueryRow(`
		SELECT tagline, homepage, trailers, trailer_url, (SELECT COUNT(*) FROM media_cast WHERE media_id = $1)
		FROM media WHERE id = $1`, id).Scan(&tagline, &homepage, &trailers, &link, &credits); err != nil {
		t.Fatal(err)
	}
	if trailers != `{"en":"https://www.youtube.com/watch?v=abc"}` || link != "https://www.youtube.com/watch?v=abc" {
		t.Errorf("trailers = %q, trailer_url = %q, want the trailer stored", trailers, link)
	}
	if tagline != "Curated" || homepage.Valid || credits != 0 {
		t.Errorf("tagline = %q, homepage = %q, credits = %d, want the locked title untouched", tagline, homepage.String, credits)
	}
	if synced, syncErr := f.syncState(t, id); synced.Valid || syncErr.Valid {
		t.Errorf("cast state = %v, %v, want no cast sync recorded for a locked title", synced, syncErr)
	}
	if n := f.server.sweepMissingCast(false); n != 0 {
		t.Errorf("a second sweep processed %d titles, want none", n)
	}
}

// TMDB removes and merges entries, and a title that keeps such an id fails every sync for good
func TestADeadTMDBIDIsDroppedAndTheTitleQueuedForANewMatch(t *testing.T) {
	f := newCastFixture(t, "test-key")
	dead := f.insertMovie(t, "Removed At TMDB", new(606))
	f.exec(`UPDATE media SET metadata_status = 'matched', metadata_attempted_at = NOW(), imdb_id = 'tt0000606' WHERE id = $1`, dead)
	locked := f.insertMovie(t, "Removed And Locked", new(607))
	f.exec(`UPDATE media SET metadata_status = 'matched', metadata_locked = TRUE WHERE id = $1`, locked)
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"status_code": 34}`))}, nil
	})
	f.server.sweepMissingCast(false)

	var tmdbID sql.NullInt64
	var status string
	var attempted sql.NullTime
	var imdbID string
	if err := f.db.QueryRow(`SELECT tmdb_id, metadata_status, metadata_attempted_at, imdb_id FROM media WHERE id = $1`, dead).
		Scan(&tmdbID, &status, &attempted, &imdbID); err != nil {
		t.Fatal(err)
	}
	if tmdbID.Valid || status != "pending" || attempted.Valid || imdbID != "tt0000606" {
		t.Errorf("tmdb_id = %v, status = %q, attempted = %v, imdb_id = %q, want the dead id gone and the title pending with its other ids", tmdbID, status, attempted, imdbID)
	}
	if synced, syncErr := f.syncState(t, dead); synced.Valid || syncErr.Valid {
		t.Errorf("cast state = %v, %v, want no failure recorded for a requeued title", synced, syncErr)
	}
	if item, err := f.server.loadMetadataReviewItem(dead); err != nil || !slices.Contains(reviewStatuses, item.MetadataStatus) {
		t.Errorf("review item = %+v, err = %v, want the title in the review queue", item, err)
	}
	if err := f.db.QueryRow(`SELECT tmdb_id, metadata_status FROM media WHERE id = $1`, locked).Scan(&tmdbID, &status); err != nil {
		t.Fatal(err)
	}
	if !tmdbID.Valid || status != "matched" {
		t.Errorf("locked title: tmdb_id = %v, status = %q, want it left as its owner locked it", tmdbID, status)
	}
	if _, syncErr := f.syncState(t, locked); !syncErr.Valid {
		t.Error("a locked title with a dead id records the failure, or it would be asked in every sweep")
	}
}

func TestEnrichmentCancellationPreservesRetry(t *testing.T) {
	for _, stage := range []string{"credits", "identity", "image"} {
		t.Run(stage, func(t *testing.T) {
			f := newCastFixture(t, "test-key")
			id := f.insertMovie(t, "Cancelled", new(603))
			f.server.config = &config.Config{MetadataCachePath: t.TempDir()}
			if stage == "identity" {
				f.exec(`UPDATE media SET tmdb_id = NULL, imdb_id = 'tt0113277' WHERE id = $1`, id)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			entered := make(chan struct{}, 1)
			interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
				if stage == "image" && req.URL.Host == "api.themoviedb.org" {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"credits":{"cast":[{"id":7,"name":"Actor","profile_path":"/portrait.jpg"}]}}`))}, nil
				}
				entered <- struct{}{}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			done := make(chan error, 1)
			go func() { done <- f.server.enrichMatchedMedia(ctx, id) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("enrichment did not request metadata")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("enrichment ignored cancellation")
			}
			if stamp, syncErr := f.syncState(t, id); stamp.Valid || syncErr.Valid {
				t.Fatal("cancellation imposed a cast retry backoff")
			}
		})
	}
}

// The sidecar lists the cast, so a sync that changes the cast writes it, and a sync that learns nothing leaves the file alone
func TestACastSyncReplacesASidecarCastAndWritesTheSidecarOnce(t *testing.T) {
	f := newCastFixture(t, "test-key")
	root := t.TempDir()
	f.server.config = &config.Config{MediaPath: root, MetadataCachePath: root}
	settings := f.server.currentMetadataSettings()
	settings.WriteNFO = true
	settings.CastLocalImages = new(false)
	f.server.metadataSettings.set(settings)

	id := f.insertMovie(t, "Heat", new(949))
	other := f.insertMovie(t, "Other", nil)
	video := filepath.Join(root, "movies", "Heat", "Heat.mkv")
	if err := os.MkdirAll(filepath.Dir(video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'movies/Heat/Heat.mkv')`, id)
	fromFile, shared := uuid.New(), uuid.New()
	f.exec(`INSERT INTO people (id, name) VALUES ($1, 'Only In The File'), ($2, 'In Two Files')`, fromFile, shared)
	f.exec(`INSERT INTO media_cast (media_id, person_id, cast_order) VALUES ($1, $2, 0), ($1, $3, 1), ($4, $3, 0)`, id, fromFile, shared, other)
	interceptEnrichment(t, func(*http.Request) (*http.Response, error) {
		body := `{"credits": {"cast": [{"id": 1158, "name": "Al Pacino", "character": "Vincent Hanna", "order": 0}]}}`
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	if n := f.server.sweepMissingCast(false); n != 1 {
		t.Fatalf("the sweep processed %d titles, want 1", n)
	}
	var names string
	if err := f.db.QueryRow(`SELECT name FROM people p JOIN media_cast mc ON mc.person_id = p.id WHERE mc.media_id = $1`, id).Scan(&names); err != nil || names != "Al Pacino" {
		t.Fatalf("cast = %q, %v, want the cast TMDB gave", names, err)
	}
	var left int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM people WHERE id = $1`, fromFile).Scan(&left); err != nil || left != 0 {
		t.Errorf("a person only the replaced sidecar cast named is still stored: %d, %v", left, err)
	}
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM people WHERE id = $1`, shared).Scan(&left); err != nil || left != 1 {
		t.Errorf("a person another title still lists was removed: %d, %v", left, err)
	}
	nfoPath := filepath.Join(root, "movies", "Heat", "Heat.nfo")
	written, err := os.ReadFile(nfoPath)
	if err != nil || !strings.Contains(string(written), "<name>Al Pacino</name>") || !strings.Contains(string(written), "<role>Vincent Hanna</role>") {
		t.Fatalf("the sidecar does not list the new cast: %v\n%s", err, written)
	}

	if err := os.Remove(nfoPath); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media SET cast_synced_at = NULL WHERE id = $1`, id)
	if n := f.server.sweepMissingCast(false); n != 1 {
		t.Fatalf("the second sweep processed %d titles, want 1", n)
	}
	if _, err := os.Stat(nfoPath); !os.IsNotExist(err) {
		t.Errorf("a sync that learned nothing wrote the sidecar again: %v", err)
	}
}

// New servers read the age rating Kids mode filters on from the sidecar, so the sweep that learns the rating has to write it there
func TestTheCertificationSweepWritesTheRatingIntoTheSidecar(t *testing.T) {
	f := newCastFixture(t, "test-key")
	root := t.TempDir()
	f.server.config = &config.Config{MediaPath: root, MetadataCachePath: root}
	settings := f.server.currentMetadataSettings()
	settings.WriteNFO = true
	settings.CertificationCountry = "DE"
	f.server.metadataSettings.set(settings)
	rated, unrated := f.insertMovie(t, "Rated", new(949)), f.insertMovie(t, "Unrated", new(950))
	f.exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'movies/Rated/Rated.mkv'), ($2, 'movies/Unrated/Unrated.mkv')`, rated, unrated)
	interceptEnrichment(t, func(req *http.Request) (*http.Response, error) {
		body := `{"results": []}`
		if strings.Contains(req.URL.Path, "/949/") {
			body = `{"results": [{"iso_3166_1": "DE", "release_dates": [{"certification": "16"}]}]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if n := f.server.sweepMissingCertifications(); n != 2 {
		t.Fatalf("the sweep processed %d titles, want 2", n)
	}
	written, err := os.ReadFile(filepath.Join(root, "movies", "Rated", "Rated.nfo"))
	if err != nil || !strings.Contains(string(written), "<mpaa>16</mpaa>") {
		t.Errorf("the sidecar lacks the rating the sweep stored: %v\n%s", err, written)
	}
	if _, err := os.Stat(filepath.Join(root, "movies", "Unrated", "Unrated.nfo")); !os.IsNotExist(err) {
		t.Errorf("a title TMDB has no rating for got a sidecar from the sweep: %v", err)
	}
}

func TestABookSeriesRenameWritesSidecarsOnlyWhereTheyAreSwitchedOn(t *testing.T) {
	for _, writeNFO := range []bool{false, true} {
		t.Run(fmt.Sprintf("WriteNFO=%v", writeNFO), func(t *testing.T) {
			f := newCastFixture(t, "test-key")
			root := t.TempDir()
			f.server.config = &config.Config{MediaPath: root, MetadataCachePath: root}
			settings := f.server.currentMetadataSettings()
			settings.WriteNFO = writeNFO
			f.server.metadataSettings.set(settings)
			book := uuid.New()
			f.exec(`INSERT INTO media (id, library_id, title, media_type, book_series) VALUES ($1, $2, 'Folge 1', 'audiobook', 'Die Serie')`, book, f.libraryID)
			f.exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'books/Folge 1/01.mp3')`, book)
			f.server.rewriteBookSeriesNFOs(f.libraryID, "Die Serie")
			_, err := os.Stat(filepath.Join(root, "books", "Folge 1", "album.nfo"))
			if writeNFO && err != nil {
				t.Errorf("the sidecar was not written: %v", err)
			}
			if !writeNFO && !os.IsNotExist(err) {
				t.Errorf("a server that writes no sidecars wrote one: %v", err)
			}
		})
	}
}
