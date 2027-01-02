// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests which titles leave a library with a removed folder, and which move to the library that names it now

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func setLibraryPaths(t *testing.T, r *Scanner, library *models.Library, paths ...string) {
	t.Helper()
	if _, err := r.deps.DB.Exec(`DELETE FROM library_paths WHERE library_id = $1`, library.ID); err != nil {
		t.Fatal(err)
	}
	library.Paths = nil
	for _, path := range paths {
		if _, err := r.deps.DB.Exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, $2)`, library.ID, path); err != nil {
			t.Fatal(err)
		}
		library.Paths = append(library.Paths, models.LibraryPath{Path: path})
	}
}

func addLibrary(t *testing.T, r *Scanner, libraryType string, paths ...string) *models.Library {
	t.Helper()
	library := &models.Library{ID: uuid.New(), Name: "second", LibraryType: libraryType}
	if _, err := r.deps.DB.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, $2, $3)`, library.ID, library.Name, libraryType); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = r.deps.DB.Exec(`DELETE FROM media WHERE library_id = $1`, library.ID)
		_, _ = r.deps.DB.Exec(`DELETE FROM libraries WHERE id = $1`, library.ID)
	})
	setLibraryPaths(t, r, library, paths...)
	return library
}

func isHidden(t *testing.T, r *Scanner, mediaID uuid.UUID) bool {
	t.Helper()
	return countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1 AND missing_since IS NULL`, mediaID) == 0
}

func TestARemovedFolderHidesItsTitlesUntilItReturns(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	setLibraryPaths(t, r, library, "movies")
	touch(t, root, "movies/Stays.mkv")
	touch(t, root, "old/Leaves.mkv")
	touch(t, root, "movies-archive/Neighbour.mkv")
	stays := insertMedia(t, r, library, "Stays", "movie", "movies/Stays.mkv")
	leaves := insertMedia(t, r, library, "Leaves", "movie", "old/Leaves.mkv")
	neighbour := insertMedia(t, r, library, "Neighbour", "movie", "movies-archive/Neighbour.mkv")
	seedMediaAssociations(t, r, leaves, fileIDOf(t, r, leaves))

	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if isHidden(t, r, stays) || !isHidden(t, r, leaves) || !isHidden(t, r, neighbour) {
		t.Fatalf("hidden: inside %v, outside %v, same prefix %v, want only the last two", isHidden(t, r, stays), isHidden(t, r, leaves), isHidden(t, r, neighbour))
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_id = $1`, leaves); n != 1 {
		t.Error("the watch history went with the folder")
	}

	setLibraryPaths(t, r, library, "movies", "old")
	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if isHidden(t, r, leaves) {
		t.Error("the title stays hidden although its folder is back")
	}
}

func TestARemovedFolderChangesNothingWhileAnotherFolderIsOffline(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "movie")
	setLibraryPaths(t, r, library, "movies", "offline")
	touch(t, root, "movies/Stays.mkv")
	touch(t, root, "old/Leaves.mkv")
	insertMedia(t, r, library, "Stays", "movie", "movies/Stays.mkv")
	leaves := insertMedia(t, r, library, "Leaves", "movie", "old/Leaves.mkv")
	if err := os.RemoveAll(filepath.Join(root, "offline")); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupMissingFiles(context.Background(), library, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if isHidden(t, r, leaves) {
		t.Error("a title was hidden although a folder of the library could not be read")
	}
}

func TestAFolderMovesBetweenLibrariesWithItsHistory(t *testing.T) {
	r, first, root := newFilesystemScanner(t, "movie")
	setLibraryPaths(t, r, first, "movies")
	for _, rel := range []string{"movies/Stays.mkv", "moved/Goes.mkv", "moved/Half 1.mkv", "movies/Half 2.mkv"} {
		touch(t, root, rel)
	}
	stays := insertMedia(t, r, first, "Stays", "movie", "movies/Stays.mkv")
	goes := insertMedia(t, r, first, "Goes", "movie", "moved/Goes.mkv")
	half := insertMedia(t, r, first, "Half", "movie", "moved/Half 1.mkv", "movies/Half 2.mkv")
	seedMediaAssociations(t, r, goes, fileIDOf(t, r, goes))
	second := addLibrary(t, r, "movie", "moved")

	if err := r.claimReleasedFolders(context.Background(), second, quietLogger()); err != nil {
		t.Fatal(err)
	}
	libraryOf := func(id uuid.UUID) (owner uuid.UUID) {
		if err := r.deps.DB.QueryRow(`SELECT library_id FROM media WHERE id = $1`, id).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	if libraryOf(goes) != second.ID {
		t.Error("the title of the moved folder stayed in its former library")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM play_events WHERE media_id = $1`, goes); n != 1 {
		t.Error("the watch history did not move with the title")
	}
	if libraryOf(stays) != first.ID || libraryOf(half) != first.ID {
		t.Error("a title with a file in the former library moved too")
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media_files WHERE media_id = $1`, half); n != 1 {
		t.Errorf("the shared title keeps %d files, want only the one in its own library", n)
	}
}

func TestAFolderBothLibrariesNameStaysWhereItIs(t *testing.T) {
	r, first, root := newFilesystemScanner(t, "movie")
	setLibraryPaths(t, r, first, "media")
	touch(t, root, "media/new/Film.mkv")
	film := insertMedia(t, r, first, "Film", "movie", "media/new/Film.mkv")
	second := addLibrary(t, r, "movie", "media/new")
	if err := r.claimReleasedFolders(context.Background(), second, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1 AND library_id = $2`, film, first.ID); n != 1 {
		t.Error("a title left a library that still names its folder")
	}
}

func TestALibraryOfAnotherTypeReadsTheFolderAnew(t *testing.T) {
	r, first, root := newFilesystemScanner(t, "movie")
	setLibraryPaths(t, r, first, "movies")
	touch(t, root, "shows/Pilot.mkv")
	wrong := insertMedia(t, r, first, "Pilot", "movie", "shows/Pilot.mkv")
	second := addLibrary(t, r, "tv", "shows")
	if err := r.claimReleasedFolders(context.Background(), second, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, r, `SELECT COUNT(*) FROM media WHERE id = $1`, wrong); n != 0 {
		t.Error("the film still holds the path of an episode, so the series library cannot index it")
	}
}
