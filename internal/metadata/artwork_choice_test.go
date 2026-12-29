// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// An admin's image outranks local art and every later automatic run until the admin removes it

package metadata

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func pngBytes(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for x := range 4 {
		for y := range 4 {
			img.Set(x, y, color.RGBA{R: shade, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAnExplicitCoverOutranksLocalArtUntilRemoved(t *testing.T) {
	db := dbtest.Open(t)
	libraryID, mediaID := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'choice-scratch', 'audiobooks')`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Book', 'audiobook')`, mediaID, libraryID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
	})

	matchCover, otherCover := pngBytes(t, 10), pngBytes(t, 200)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		if r.URL.Path == "/match.png" {
			_, _ = w.Write(matchCover)
			return
		}
		_, _ = w.Write(otherCover)
	}))
	defer source.Close()

	dir := t.TempDir()
	track := filepath.Join(dir, "01 - Kapitel.m4b")
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := models.MetadataSettings{StoreMode: "local"}
	newCtx := func(explicit bool) ApplyContext {
		return ApplyContext{Context: context.Background(), DB: db, Fetcher: NewMetadataFetcher(settings), Settings: settings,
			ExplicitArtwork: explicit, AssetURL: func(base, path string) *string {
				url := "/assets/" + filepath.Base(path)
				return &url
			}}
	}
	poster := func() (string, bool) {
		var url string
		var chosen bool
		if err := db.QueryRow(`SELECT COALESCE(poster_url, ''), poster_chosen FROM media WHERE id = $1`, mediaID).Scan(&url, &chosen); err != nil {
			t.Fatal(err)
		}
		return url, chosen
	}

	matchURL, otherURL := source.URL+"/match.png", source.URL+"/other.png"
	explicit := newCtx(true)
	written := explicit.applyAlbumCover(mediaID, dir, track, &matchURL)
	if url, chosen := poster(); url != "/assets/01 - Kapitel.poster.png" || !chosen {
		t.Fatalf("after an explicit match the poster is %q chosen=%v, want the match cover, chosen", url, chosen)
	}

	automatic := newCtx(false)
	automatic.applyAlbumCover(mediaID, dir, track, &otherURL)
	automatic.ApplyLocalArtwork(mediaID, dir, DiscoverArtwork(dir))
	if url, chosen := poster(); url != "/assets/01 - Kapitel.poster.png" || !chosen {
		t.Errorf("an automatic run moved the chosen poster to %q chosen=%v", url, chosen)
	}
	if got, err := os.ReadFile(written); err != nil || !bytes.Equal(got, matchCover) {
		t.Error("an automatic run overwrote the bytes of the chosen cover")
	}

	if err := ClearMediaArtwork(context.Background(), db, mediaID, "poster"); err != nil {
		t.Fatal(err)
	}
	automatic.applyAlbumCover(mediaID, dir, track, &otherURL)
	if url, chosen := poster(); url != "/assets/cover.jpg" || chosen {
		t.Errorf("once the choice is removed the poster is %q chosen=%v, want the local cover again", url, chosen)
	}
}

func TestLocalArtworkMatchesAnyCase(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Cover.JPG", "FOLDER.png", "Fanart.Jpg", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	art := DiscoverArtwork(dir)
	if art.PosterPath != filepath.Join(dir, "FOLDER.png") {
		t.Errorf("poster = %q, want folder before cover whatever the case", art.PosterPath)
	}
	if art.BackdropPath != filepath.Join(dir, "Fanart.Jpg") {
		t.Errorf("backdrop = %q", art.BackdropPath)
	}
	if got := LocalArtworkFiles(dir, "poster"); len(got) != 2 {
		t.Errorf("poster files = %v, want both local posters", got)
	}
}

func TestOnlyAHandPickedMatchReleasesTheImageChosenForTheEarlierTitle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit bool
		wantURL  string
		chosen   bool
	}{
		{"a match picked by hand drops the old choice", true, "", false},
		{"an automatic new identity keeps the choice", false, "/assets/picked.jpg", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dbtest.Open(t)
			libraryID, mediaID := uuid.New(), uuid.New()
			if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'release-scratch', 'movie')`, libraryID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`
				INSERT INTO media (id, library_id, title, media_type, poster_url, poster_chosen, backdrop_url, backdrop_chosen)
				VALUES ($1, $2, 'Wrong film', 'movie', '/assets/picked.jpg', TRUE, '/assets/picked.jpg', TRUE)`, mediaID, libraryID); err != nil {
				t.Fatal(err)
			}
			apply := ApplyContext{Context: t.Context(), DB: db, NewIdentity: true, ExplicitArtwork: tc.explicit}
			details := &MovieDetails{TitleDetails: TitleDetails{Title: "Right film", ID: "42"}}
			if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "film.mkv"), details, "tmdb"); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"poster", "backdrop"} {
				var url string
				var chosen bool
				if err := db.QueryRow(`SELECT COALESCE(`+kind+`_url, ''), `+kind+`_chosen FROM media WHERE id = $1`, mediaID).Scan(&url, &chosen); err != nil {
					t.Fatal(err)
				}
				if url != tc.wantURL || chosen != tc.chosen {
					t.Errorf("%s is %q chosen=%v, want %q chosen=%v", kind, url, chosen, tc.wantURL, tc.chosen)
				}
			}
		})
	}
}
