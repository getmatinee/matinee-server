// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scanner tests that need a real database, on a private temp SQLite file or the scratch PostgreSQL MATINEE_TEST_DATABASE_URL names

package scanner

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

const testMediaRoot = "/media"

func newTestScanner(t *testing.T, libraryType string) (*Scanner, *models.Library) {
	t.Helper()
	db := dbtest.Open(t)

	library := &models.Library{ID: uuid.New(), Name: "scratch", LibraryType: libraryType}
	if _, err := db.Exec(`
		INSERT INTO libraries (id, name, library_type) VALUES ($1, $2, $3)
	`, library.ID, library.Name, library.LibraryType); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM media WHERE library_id = $1`, library.ID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, library.ID)
	})

	scanner := New(Deps{
		DB:       db,
		Config:   &config.Config{MediaPath: testMediaRoot},
		LogDebug: func(string, ...any) {},
		RelativeFromMediaRoot: func(path string) string {
			return strings.TrimPrefix(strings.TrimPrefix(path, testMediaRoot), "/")
		},
		MetadataSettingsForLibrary: func(*models.Library) models.MetadataSettings { return models.MetadataSettings{} },
		NewMetadataApplyContext: func(ctx context.Context, settings models.MetadataSettings) metadata.ApplyContext {
			return metadata.ApplyContext{Context: ctx, DB: db, Settings: settings}
		},
	})
	return scanner, library
}

func insertMedia(t *testing.T, r *Scanner, library *models.Library, title, mediaType string, paths ...string) uuid.UUID {
	t.Helper()
	mediaID := uuid.New()
	if _, err := r.deps.DB.Exec(`
		INSERT INTO media (id, library_id, title, media_type, metadata_status)
		VALUES ($1, $2, $3, $4, 'unmatched')
	`, mediaID, library.ID, title, mediaType); err != nil {
		t.Fatalf("insert media: %v", err)
	}
	for i, path := range paths {
		if _, err := r.deps.DB.Exec(`
			INSERT INTO media_files (media_id, file_path, track_number) VALUES ($1, $2, $3)
		`, mediaID, path, i+1); err != nil {
			t.Fatalf("insert media file: %v", err)
		}
	}
	return mediaID
}

func TestFilmRefreshQueryReturnsOneRowPerMovie(t *testing.T) {
	r, library := newTestScanner(t, "movie")
	insertMedia(t, r, library, "Three Parter", "movie",
		"movies/Three Parter/Three Parter - part1.mkv",
		"movies/Three Parter/Three Parter - part2.mkv",
		"movies/Three Parter/Three Parter - part3.mkv")

	rows, err := r.deps.DB.Query(filmRefreshQuery, library.ID)
	if err != nil {
		t.Fatalf("film refresh query: %v", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var item refreshItem
		if err := rows.Scan(&item.mediaID, &item.title, &item.path, &item.tmdbID, &item.tvdbID); err != nil {
			t.Fatalf("scan: %v", err)
		}
		paths = append(paths, item.path)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("a movie in three parts must be refreshed once, got %d rows: %v", len(paths), paths)
	}
	if want := "movies/Three Parter/Three Parter - part1.mkv"; paths[0] != want {
		t.Errorf("path = %q, want the first part %q", paths[0], want)
	}
}

func TestRetryRecordsAttemptForPathlessRow(t *testing.T) {
	r, library := newTestScanner(t, "movie")
	mediaID := insertMedia(t, r, library, "Vanished", "movie")

	if err := r.retryUnmatchedLibraryMetadata(context.Background(), library, jobLogger(func(string, string) {}), nil, time.Time{}); err != nil {
		t.Fatalf("first retry: %v", err)
	}
	var attempted sql.NullTime
	if err := r.deps.DB.QueryRow(`SELECT metadata_attempted_at FROM media WHERE id = $1`, mediaID).Scan(&attempted); err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	if !attempted.Valid {
		t.Fatal("a row without a path must still record its attempt")
	}

	var logged []string
	logf := jobLogger(func(_, message string) {
		logged = append(logged, message)
	})
	if err := r.retryUnmatchedLibraryMetadata(context.Background(), library, logf, nil, time.Now().Add(-metadataRetryBackoff)); err != nil {
		t.Fatalf("second retry: %v", err)
	}
	for _, line := range logged {
		if strings.HasPrefix(line, "Skipping") {
			t.Error("the backoff must not re-select a row whose attempt was just recorded")
		}
	}
}

func TestAdoptFlatMediaIgnoresLookalikeFolder(t *testing.T) {
	r, library := newTestScanner(t, "documentary")
	seriesID := insertMedia(t, r, library, "Deep Sea", "documentary_series")
	if _, err := r.deps.DB.Exec(`
		INSERT INTO tv_series (media_id, root_path) VALUES ($1, $2)
	`, seriesID, "docs/Deep_Sea"); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	insertMedia(t, r, library, "Episode One", "documentary", "docs/Deep_Sea/ep1.mkv")
	lookalikeID := insertMedia(t, r, library, "Other Film", "documentary", "docs/DeepXSea/ep1.mkv")

	if adopted, err := r.adoptFlatMediaIntoSeries(context.Background(), library, testMediaRoot+"/docs/Deep_Sea"); adopted != 1 || err != nil {
		t.Fatalf("adopted %d flat items, want exactly the one below the folder", adopted)
	}

	var owner uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT media_id FROM media_files WHERE file_path = $1`, "docs/DeepXSea/ep1.mkv").Scan(&owner); err != nil {
		t.Fatalf("read lookalike file: %v", err)
	}
	if owner != lookalikeID {
		t.Errorf("the underscore in the folder name matched a sibling folder, file now belongs to %s", owner)
	}
	var lookalikeExists bool
	if err := r.deps.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM media WHERE id = $1)`, lookalikeID).Scan(&lookalikeExists); err != nil {
		t.Fatalf("read lookalike media: %v", err)
	}
	if !lookalikeExists {
		t.Error("a media row outside the folder must survive the adoption")
	}
	var adoptedOwner uuid.UUID
	if err := r.deps.DB.QueryRow(`SELECT media_id FROM media_files WHERE file_path = $1`, "docs/Deep_Sea/ep1.mkv").Scan(&adoptedOwner); err != nil {
		t.Fatalf("read adopted file: %v", err)
	}
	if adoptedOwner != seriesID {
		t.Errorf("file below the folder was not adopted, owner = %s", adoptedOwner)
	}
}

func TestReidentifyWithoutProviderPreservesMatchAndCast(t *testing.T) {
	r, library := newTestScanner(t, "movie")
	r.deps.LoadLibrary = func(uuid.UUID) (*models.Library, error) { return library, nil }
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	mediaID := insertMedia(t, r, library, "Heat", "movie", "movies/Heat.mkv")
	if _, err := r.deps.DB.Exec(`
		UPDATE media SET tmdb_id = 949, cast_synced_at = NOW(), cast_sync_error = 'boom' WHERE id = $1
	`, mediaID); err != nil {
		t.Fatalf("seed cast sync state: %v", err)
	}

	job := &models.LibraryJob{
		ID:        uuid.New(),
		LibraryID: library.ID,
		Payload:   map[string]any{"mode": "reset", "reidentify": true},
	}
	if err := r.runMetadataRefreshJob(context.Background(), job, jobLogger(func(string, string) {}), nil); err != nil {
		t.Fatalf("metadata refresh: %v", err)
	}

	var tmdbID sql.NullInt64
	var syncedAt sql.NullTime
	var syncErr sql.NullString
	if err := r.deps.DB.QueryRow(`
		SELECT tmdb_id, cast_synced_at, cast_sync_error FROM media WHERE id = $1
	`, mediaID).Scan(&tmdbID, &syncedAt, &syncErr); err != nil {
		t.Fatalf("read media: %v", err)
	}
	if !tmdbID.Valid || tmdbID.Int64 != 949 || !syncedAt.Valid || syncErr.String != "boom" {
		t.Errorf("unavailable provider changed the stored identity or cast state: %v %v %v", tmdbID, syncedAt, syncErr)
	}
}

// os.FileInfo with only the two fields the scanner reads off a file
type statInfo struct {
	size  int64
	mtime int64
}

func (s statInfo) Name() string       { return "episode.mkv" }
func (s statInfo) Size() int64        { return s.size }
func (s statInfo) Mode() os.FileMode  { return 0o644 }
func (s statInfo) ModTime() time.Time { return time.Unix(s.mtime, 0) }
func (s statInfo) IsDir() bool        { return false }
func (s statInfo) Sys() any           { return nil }

func TestSeriesMediaFileSkipsUnchangedStat(t *testing.T) {
	r, library := newTestScanner(t, "tv")
	mediaID := insertMedia(t, r, library, "Known Show", "tv_series", "tv/Known Show/S01E01.mkv")

	var kf knownMediaFile
	if err := r.deps.DB.QueryRow(`
		SELECT id FROM media_files WHERE media_id = $1
	`, mediaID).Scan(&kf.id); err != nil {
		t.Fatalf("read media file: %v", err)
	}
	kf.mediaID = mediaID
	kf.fileSize = sql.NullInt64{Int64: 100, Valid: true}
	kf.mtime = sql.NullInt64{Int64: 1000, Valid: true}

	// The row carries values the preloaded state does not know about, so any write at all is visible
	if _, err := r.deps.DB.Exec(`
		UPDATE media_files SET file_size = 999, mtime = 999 WHERE id = $1
	`, kf.id); err != nil {
		t.Fatalf("seed stats: %v", err)
	}

	path := testMediaRoot + "/tv/Known Show/S01E01.mkv"
	known := map[string]knownMediaFile{"tv/Known Show/S01E01.mkv": kf}
	if err := runScannerTransaction(r, func(tx *sql.Tx) error {
		_, err := r.ensureSeriesMediaFile(tx, mediaID, path, statInfo{size: 100, mtime: 1000}, known)
		return err
	}); err != nil {
		t.Fatalf("unchanged episode: %v", err)
	}
	var size, mtime int64
	if err := r.deps.DB.QueryRow(`SELECT file_size, mtime FROM media_files WHERE id = $1`, kf.id).Scan(&size, &mtime); err != nil {
		t.Fatalf("read stats: %v", err)
	}
	if size != 999 || mtime != 999 {
		t.Errorf("an unchanged episode must not write its stats, row is %d/%d", size, mtime)
	}

	if err := runScannerTransaction(r, func(tx *sql.Tx) error {
		_, err := r.ensureSeriesMediaFile(tx, mediaID, path, statInfo{size: 200, mtime: 2000}, known)
		return err
	}); err != nil {
		t.Fatalf("changed episode: %v", err)
	}
	if err := r.deps.DB.QueryRow(`SELECT file_size, mtime FROM media_files WHERE id = $1`, kf.id).Scan(&size, &mtime); err != nil {
		t.Fatalf("read stats: %v", err)
	}
	if size != 200 || mtime != 2000 {
		t.Errorf("a changed episode must persist its stats, row is %d/%d", size, mtime)
	}
}

// Read from the database so it is compared against itself rather than a Go clock in another timezone
func attemptStamp(t *testing.T, r *Scanner, mediaID uuid.UUID) time.Time {
	t.Helper()
	var attempted sql.NullTime
	if err := r.deps.DB.QueryRow(`SELECT metadata_attempted_at FROM media WHERE id = $1`, mediaID).Scan(&attempted); err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	return attempted.Time
}

// Metadata fetch reaches no network, which is enough to see which rows a pass selects
func localOnlyScanner(t *testing.T, libraryType string) (*Scanner, *models.Library) {
	t.Helper()
	r, library := newTestScanner(t, libraryType)
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	r.deps.NewMetadataApplyContext = func(ctx context.Context, settings models.MetadataSettings) metadata.ApplyContext {
		return metadata.ApplyContext{Context: ctx, DB: r.deps.DB, Settings: settings}
	}
	return r, library
}

// Items that did match something are merely thin and wait out the backoff
func TestRetrySkipsTheBackoffForItemsThatMatchedNothing(t *testing.T) {
	r, library := localOnlyScanner(t, "movie")
	unmatched := insertMedia(t, r, library, "Never Found", "movie", "movies/never.mkv")
	matched := insertMedia(t, r, library, "Thin Match", "movie", "movies/thin.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media SET tmdb_id = 99 WHERE id = $1`, matched); err != nil {
		t.Fatalf("mark matched: %v", err)
	}
	// Both were attempted a while ago but well inside the backoff
	if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_attempted_at = NOW() - INTERVAL '1 hour'`); err != nil {
		t.Fatalf("stamp attempts: %v", err)
	}
	beforeUnmatched := attemptStamp(t, r, unmatched)
	beforeMatched := attemptStamp(t, r, matched)

	if err := r.retryUnmatchedLibraryMetadata(context.Background(), library, jobLogger(func(string, string) {}), nil, time.Now().Add(-metadataRetryBackoff)); err != nil {
		t.Fatalf("retry: %v", err)
	}

	if attemptStamp(t, r, unmatched).Equal(beforeUnmatched) {
		t.Error("an item that matched nothing was held back by the backoff")
	}
	if !attemptStamp(t, r, matched).Equal(beforeMatched) {
		t.Error("an item that already has a provider id was retried inside its backoff")
	}
}

// Rows with neither a file nor a series folder can never match, so without the backoff every scan would retry them forever
func TestRetryKeepsTheBackoffForRowsWithNothingToSearch(t *testing.T) {
	r, library := localOnlyScanner(t, "movie")
	pathless := insertMedia(t, r, library, "Vanished", "movie")
	if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_attempted_at = NOW() - INTERVAL '1 hour'`); err != nil {
		t.Fatalf("stamp attempt: %v", err)
	}
	before := attemptStamp(t, r, pathless)

	if err := r.retryUnmatchedLibraryMetadata(context.Background(), library, jobLogger(func(string, string) {}), nil, time.Now().Add(-metadataRetryBackoff)); err != nil {
		t.Fatalf("retry: %v", err)
	}

	if !attemptStamp(t, r, pathless).Equal(before) {
		t.Error("a row with nothing to search on was retried inside its backoff")
	}
}

// Cast and age certification come with the match instead of waiting for the periodic sweeps
func TestMatchedItemIsEnrichedImmediately(t *testing.T) {
	r, library := localOnlyScanner(t, "movie")
	mediaID := insertMedia(t, r, library, "Heat", "movie", "movies/Heat.mkv")

	var enriched []uuid.UUID
	r.deps.EnrichMatchedMedia = func(_ context.Context, id uuid.UUID) error {
		enriched = append(enriched, id)
		return nil
	}

	if err := r.runMetadataFetch(context.Background(), mediaID, library, false, func(models.MetadataSettings, metadata.ApplyContext) error {
		return nil
	}); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(enriched) != 1 || enriched[0] != mediaID {
		t.Fatalf("a matched item was enriched %v, want exactly %s once", enriched, mediaID)
	}

	// Fetches that found nothing have nothing to enrich against
	enriched = nil
	if err := r.runMetadataFetch(context.Background(), mediaID, library, false, func(models.MetadataSettings, metadata.ApplyContext) error {
		return errNoMediaPath
	}); err == nil {
		t.Fatal("the failing fetch reported success")
	}
	if len(enriched) != 0 {
		t.Errorf("a failed fetch still asked for enrichment: %v", enriched)
	}
}

// Locked items were curated by the viewer, so nothing reaches out on their behalf
func TestLockedItemIsNotEnriched(t *testing.T) {
	r, library := localOnlyScanner(t, "movie")
	mediaID := insertMedia(t, r, library, "Curated", "movie", "movies/Curated.mkv")
	if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_locked = TRUE WHERE id = $1`, mediaID); err != nil {
		t.Fatalf("lock: %v", err)
	}

	called := false
	r.deps.EnrichMatchedMedia = func(context.Context, uuid.UUID) error {
		called = true
		return nil
	}
	if err := r.runMetadataFetch(context.Background(), mediaID, library, false, func(models.MetadataSettings, metadata.ApplyContext) error {
		return nil
	}); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if called {
		t.Error("a locked item was enriched")
	}
}

func runScannerTransaction(r *Scanner, fn func(*sql.Tx) error) error {
	tx, err := r.deps.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
