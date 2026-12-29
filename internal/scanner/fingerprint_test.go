// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Fingerprints must survive renames, detect sampled changes and avoid rewriting unchanged receipts

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestFingerprintSamplesAndSmallFiles(t *testing.T) {
	for _, size := range []int{1, fingerprintBlock - 1, fingerprintBlock, 3 * fingerprintBlock, 8 * fingerprintBlock} {
		path := filepath.Join(t.TempDir(), "film.mkv")
		data := make([]byte, size)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		original, err := fingerprintFile(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		for _, offset := range []int{0, size / 2, size - 1} {
			data[offset] = 1
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			changed, err := fingerprintFile(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			if changed.value == original.value {
				t.Errorf("missed changed sample at %d of %d bytes", offset, size)
			}
			data[offset] = 0
		}
	}
}

func TestFingerprintRejectsCancellationAndEmptyFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fingerprintFile(context.Background(), path); err == nil {
		t.Error("empty file established an identity")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fingerprintFile(ctx, path); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled fingerprint returned %v", err)
	}
	if _, err := fingerprintFile(context.Background(), filepath.Dir(path)); err == nil {
		t.Error("directory established an identity")
	}
}

func TestFingerprintReceiptsFollowFileChangesAndDeletion(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	rel := "movies/Film.mkv"
	touch(t, root, rel)
	media := insertMedia(t, r, library, "Film", "movie", rel)
	file := fileIDOf(t, r, media)
	stat, err := os.Stat(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET file_size=$1,mtime=$2 WHERE id=$3`, stat.Size(), stat.ModTime().Unix(), file); err != nil {
		t.Fatal(err)
	}
	if err := r.rememberFileFingerprints(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	first := r.loadKnownFiles(library.ID)[rel].fingerprint
	if !first.Valid {
		t.Fatal("completed inventory did not establish a fingerprint")
	}
	remove := dbtest.FailWrites(t, r.deps.DB, "media_file_fingerprints", "INSERT")
	if err := r.rememberFileFingerprints(context.Background(), library, quietLogger()); err != nil {
		t.Fatalf("unchanged receipt was rewritten: %v", err)
	}
	remove()
	if err := os.WriteFile(filepath.Join(root, rel), []byte("y"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := stat.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(root, rel), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := r.rememberFileFingerprints(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if got := r.loadKnownFiles(library.ID)[rel].fingerprint; got != first {
		t.Fatal("a file changed after discovery overwrote the catalog identity")
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET mtime=$1 WHERE id=$2`, stamp.Unix(), file); err != nil {
		t.Fatal(err)
	}
	if got := r.loadKnownFiles(library.ID)[rel].fingerprint; got.Valid {
		t.Fatal("changed catalog stat reused an outdated fingerprint")
	}
	if err := r.rememberFileFingerprints(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if got := r.loadKnownFiles(library.ID)[rel].fingerprint; !got.Valid || got == first {
		t.Fatal("changed file did not get a new identity")
	}
	if _, err := r.deps.DB.Exec(`DELETE FROM media_files WHERE id=$1`, file); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_file_fingerprints`); n != 0 {
		t.Error("file deletion left a dead fingerprint")
	}
}

func TestScanJobEstablishesRenameIdentity(t *testing.T) {
	stubFFprobe(t)
	r, library, root := newFilesystemScanner(t, "movie")
	library.Paths = []models.LibraryPath{{Path: "movies"}}
	off := false
	library.MetadataSettings = &models.MetadataLibrarySettings{LookupsEnabled: &off}
	r.deps.LoadLibrary = func(_ uuid.UUID) (*models.Library, error) { return library, nil }
	touch(t, root, "movies/Original.mkv")
	job := &models.LibraryJob{LibraryID: library.ID}
	if err := r.runScanJob(context.Background(), job, &scanTally{}, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	before := r.loadKnownFiles(library.ID)["movies/Original.mkv"]
	if !before.fingerprint.Valid {
		t.Fatal("scan did not persist rename identity")
	}
	rename(t, root, "movies/Original.mkv", "movies/Renamed.mkv")
	if err := r.runScanJob(context.Background(), job, &scanTally{}, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	files := r.loadKnownFiles(library.ID)
	if len(files) != 1 || files["movies/Renamed.mkv"].id != before.id {
		t.Fatalf("scan duplicated renamed file: %v", files)
	}
}
