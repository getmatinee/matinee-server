// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the stored folders of a library

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestLibraryListsAndFoldersAreArraysWhenEmpty(t *testing.T) {
	f := newAuthzFixture(t)
	list := func(token string) []models.Library {
		t.Helper()
		rec := f.do(t, http.MethodGet, "/api/libraries", "", token, false)
		var libraries []models.Library
		if err := json.Unmarshal(rec.Body.Bytes(), &libraries); err != nil || rec.Code != http.StatusOK || libraries == nil {
			t.Fatalf("expected a library array, got %d %s", rec.Code, rec.Body)
		}
		return libraries
	}
	if got := list(f.adminToken); len(got) != 0 {
		t.Fatalf("fresh server returned %v", got)
	}
	f.seedLibrary(t, false)
	if got := list(f.viewerToken); len(got) != 0 {
		t.Fatalf("user without access received %v", got)
	}
	if got := list(f.adminToken); len(got) != 1 || got[0].Paths == nil || len(got[0].Paths) != 0 {
		t.Fatalf("expected one library with an empty folder array, got %v", got)
	}
}

// The folders come back in the order the admin entered them, which is also the order the scanner walks them
func TestLibraryFoldersKeepTheirOrder(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	want := []string{"/media/movies-a", "/media/movies-b", "/media/movies-c"}
	if err := f.server.replaceLibraryPaths(library, want); err != nil {
		t.Fatal(err)
	}
	loaded, err := f.server.loadLibrary(library)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range loaded.Paths {
		got = append(got, p.Path)
	}
	if !slices.Equal(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
}
