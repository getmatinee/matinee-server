// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the removal of a library with everything in it

package api

import (
	"net/http"
	"testing"
)

func TestATVLibraryIsDeletedWithItsEpisodes(t *testing.T) {
	f := newAuthzFixture(t)
	library, other := f.seedLibrary(t, false), f.seedLibrary(t, false)
	f.seedEpisodes(t, library)
	f.seedEpisodes(t, other)
	if got := f.do(t, http.MethodDelete, "/api/libraries/"+library.String(), "", f.adminToken, false); got.Code != http.StatusOK {
		t.Fatalf("the library with episodes answered %d %s", got.Code, got.Body)
	}
	for _, table := range []string{"libraries", "media", "media_files", "tv_series", "tv_seasons"} {
		var left int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&left); err != nil {
			t.Fatal(err)
		}
		want := 1
		if table == "media_files" {
			want = 2
		}
		if left != want {
			t.Errorf("%s holds %d rows, want the %d of the other library", table, left, want)
		}
	}
}
