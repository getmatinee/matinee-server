// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Scans and identity resets leave a cover an admin chose alone, unless its file is gone

package scanner

import (
	"context"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestAChosenCoverSurvivesScansAndIdentityResets(t *testing.T) {
	r, library, root := newAudiobookScanner(t)
	chosen := seedMatchedAudiobook(t, r, library, root, "Gewaehlt", "B000CHOSEN")
	automatic := seedMatchedAudiobook(t, r, library, root, "Automatisch", "B000AUTO01")
	for _, folder := range []string{"Gewaehlt", "Automatisch"} {
		touch(t, root, "books/"+folder+"/01.poster.jpg")
		touch(t, root, "books/"+folder+"/cover.jpg")
	}
	if _, err := r.deps.DB.Exec(`UPDATE media SET poster_chosen = TRUE WHERE id = $1`, chosen); err != nil {
		t.Fatal(err)
	}
	poster := func(id uuid.UUID) (string, bool) {
		var assetURL string
		var isChosen bool
		if err := r.deps.DB.QueryRow(`SELECT COALESCE(poster_url, ''), poster_chosen FROM media WHERE id = $1`, id).Scan(&assetURL, &isChosen); err != nil {
			t.Fatal(err)
		}
		return assetURL, isChosen
	}
	asset := func(rel string) string { return "/api/assets?path=" + url.QueryEscape(rel) }

	r.applyFolderCover(chosen, asset("books/Gewaehlt/cover.jpg"))
	if got, _ := poster(chosen); got != asset("books/Gewaehlt/01.poster.jpg") {
		t.Errorf("the folder cover replaced a chosen cover: %q", got)
	}

	ctx := context.Background()
	for id, folder := range map[uuid.UUID]string{chosen: "Gewaehlt", automatic: "Automatisch"} {
		if err := r.resetAlbumIdentity(ctx, library, id, filepath.Join(root, "books", folder, "01.mp3"), false); err != nil {
			t.Fatal(err)
		}
	}
	if got, isChosen := poster(chosen); got != asset("books/Gewaehlt/01.poster.jpg") || !isChosen {
		t.Errorf("an identity reset dropped the chosen cover: %q chosen=%v", got, isChosen)
	}
	if got, _ := poster(automatic); got != asset("books/Automatisch/cover.jpg") {
		t.Errorf("an identity reset kept the downloaded cover of an automatic match: %q", got)
	}

	if _, err := r.deps.DB.Exec(`UPDATE media SET poster_url = $2, poster_chosen = TRUE WHERE id = $1`, chosen, asset("books/Gewaehlt/gone.jpg")); err != nil {
		t.Fatal(err)
	}
	r.applyFolderCover(chosen, asset("books/Gewaehlt/cover.jpg"))
	if got, isChosen := poster(chosen); got != asset("books/Gewaehlt/cover.jpg") || isChosen {
		t.Errorf("a chosen cover whose file is gone kept its place: %q chosen=%v", got, isChosen)
	}
}
