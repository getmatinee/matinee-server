// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for taking a wrong catalog identity off an album, whether a shared audiobook id or music named by a sidecar in the folder above

package scanner

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// German audiobook library whose asset URLs name the path they point at
func newAudiobookScanner(t *testing.T) (*Scanner, *models.Library, string) {
	t.Helper()
	r, library, root := newFilesystemScanner(t, "audiobooks")
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderLanguage: "de-DE"}
	}
	r.deps.AssetURLFromPath = func(baseDir, candidate string) *string {
		value := "/api/assets?path=" + url.QueryEscape(strings.TrimPrefix(filepath.Join(baseDir, candidate), root+"/"))
		return &value
	}
	return r, library, root
}

func seedMatchedAudiobook(t *testing.T, r *Scanner, library *models.Library, root, folder, asin string) uuid.UUID {
	t.Helper()
	track := "books/" + folder + "/01.mp3"
	touch(t, root, track)
	id := insertMedia(t, r, library, "Geister", "audiobook", track)
	if _, err := r.deps.DB.Exec(`UPDATE media SET audible_asin = $2, book_series = 'Geister Schocker', narrator = 'Uve Teschner',
		overview = 'Ein Familienroman.', album_artist = 'Nathan Hill', metadata_status = 'matched',
		poster_url = $3 WHERE id = $1`, id, asin, "/api/assets?path="+url.QueryEscape("books/"+folder+"/01.poster.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET artist = 'Geister-Schocker', genres = '["Hoerspiel","Speech"]' WHERE media_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	apply := metadata.ApplyContext{Context: context.Background(), DB: r.deps.DB}
	if err := apply.ApplyGenres(id, []string{"Familienleben", "Belletristik"}, false); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAudiobooksSharingOneCatalogBookLoseIt(t *testing.T) {
	r, library, root := newAudiobookScanner(t)
	var shared []uuid.UUID
	for _, folder := range []string{"040 Geister-Schocker - Totengeflüster", "011_Die Karten des Blutes", "067 Die Blumen Des Bösen (2017)"} {
		shared = append(shared, seedMatchedAudiobook(t, r, library, root, folder, "B01N2WTW3N"))
	}
	touch(t, root, "books/040 Geister-Schocker - Totengeflüster/Cover.jpg")
	pair := []uuid.UUID{
		seedMatchedAudiobook(t, r, library, root, "Der Hobbit", "B0067JVXDG"),
		seedMatchedAudiobook(t, r, library, root, "Der Hobbit - Hörspiel", "B0067JVXDG"),
	}

	r.healContradictedAudiobookMatches(context.Background(), library, jobLogger(func(string, string) {}))

	type row struct {
		title, status, artist, poster, genres string
		asin, narrator, overview              *string
	}
	read := func(id uuid.UUID) row {
		var got row
		if err := r.deps.DB.QueryRow(`SELECT title, metadata_status, COALESCE(album_artist, ''), COALESCE(poster_url, ''),
			audible_asin, narrator, overview FROM media WHERE id = $1`, id).
			Scan(&got.title, &got.status, &got.artist, &got.poster, &got.asin, &got.narrator, &got.overview); err != nil {
			t.Fatal(err)
		}
		names, err := metadata.MediaGenreNames(context.Background(), r.deps.DB, id)
		if err != nil {
			t.Fatal(err)
		}
		got.genres = strings.Join(names, "|")
		return got
	}
	first := read(shared[0])
	if first.title != "040 Geister-Schocker - Totengeflüster" || first.status != "pending" || first.asin != nil || first.narrator != nil || first.overview != nil {
		t.Errorf("reset album = %+v, want the folder title, pending and no catalog id, narrator or review", first)
	}
	if first.artist != "Geister-Schocker" || first.genres != "Hörspiel" {
		t.Errorf("reset album credits %q with genres %q, want the track artist and the tag genre", first.artist, first.genres)
	}
	if !strings.Contains(first.poster, "Cover.jpg") {
		t.Errorf("reset album poster = %q, want the rip cover instead of the downloaded one", first.poster)
	}
	if third := read(shared[2]); third.title != "067 Die Blumen Des Bösen" || third.poster != "" {
		t.Errorf("reset album without a rip cover = %+v, want the title without its year and no poster", third)
	}
	for _, id := range pair {
		if got := read(id); got.asin == nil || got.status != "matched" {
			t.Errorf("an album of a pair lost its match: %+v", got)
		}
	}
}

func TestATagAddsToTheGenresOfAnAudiobook(t *testing.T) {
	r, library, root := newAudiobookScanner(t)
	touch(t, root, "books/TKKG 001/01.mp3")
	id := insertMedia(t, r, library, "Die Jagd nach den Millionendieben", "audiobook", "books/TKKG 001/01.mp3")
	apply := metadata.ApplyContext{Context: context.Background(), DB: r.deps.DB}
	if err := apply.ApplyGenres(id, []string{"Krimi", "Kinder"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET genres = '["Hoerspiel","Speech"]' WHERE media_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	tracks := []musicTrackFile{{path: filepath.Join(root, "books/TKKG 001/01.mp3")}}
	r.applyAlbumTags(context.Background(), library, id, tracks, []audioFileTags{{path: tracks[0].path}}, nil)

	names, err := metadata.MediaGenreNames(context.Background(), r.deps.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, "|"); got != "Hörspiel|Kinder|Krimi" {
		t.Errorf("genres after a tag read = %s, want the stored Krimi and Kinder plus the tag's Hörspiel", got)
	}
}

// Asset URLs name the path they point at, so a restored cover is recognizable
func newMusicScanner(t *testing.T) (*Scanner, *models.Library, string) {
	t.Helper()
	r, library, root := newFilesystemScanner(t, "music")
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderLanguage: "de-DE"}
	}
	r.deps.AssetURLFromPath = func(baseDir, candidate string) *string {
		value := "/api/assets?path=" + url.QueryEscape(strings.TrimPrefix(filepath.Join(baseDir, candidate), root+"/"))
		return &value
	}
	return r, library, root
}

func seedMatchedAlbum(t *testing.T, r *Scanner, library *models.Library, root, folder, title, artist, releaseID string, tracks int) uuid.UUID {
	t.Helper()
	var paths []string
	for i := 1; i <= tracks; i++ {
		track := fmt.Sprintf("%s/%02d.flac", folder, i)
		touch(t, root, track)
		paths = append(paths, track)
	}
	id := insertMedia(t, r, library, title, "music", paths...)
	if _, err := r.deps.DB.Exec(`UPDATE media SET musicbrainz_id = $2, album_artist = $3, metadata_status = 'matched',
		overview = 'From the sidecar.' WHERE id = $1`, id, releaseID, artist); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET artist = $2 WHERE media_id = $1`, id, artist); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLooseTracksInAnArtistFolderLoseTheAlbumsMatch(t *testing.T) {
	r, library, root := newMusicScanner(t)
	const release = "78c4271f-a733-41e3-85bc-5cc7f38bc8dc"
	loose := seedMatchedAlbum(t, r, library, root, "music/Wiz Khalifa", "Rolling Papers", "Wiz Khalifa", release, 3)
	real := seedMatchedAlbum(t, r, library, root, "music/Wiz Khalifa/Rolling Papers (2011)", "Rolling Papers", "Wiz Khalifa", release, 2)

	// Album folders holding a vinyl rip share the id legitimately, since the folder is not the artist
	const connection = "aaaaaaaa-0000-4000-8000-000000000001"
	album := seedMatchedAlbum(t, r, library, root, "music/Papa Roach/The Connection (2012)", "The Connection", "Papa Roach", connection, 2)
	vinyl := seedMatchedAlbum(t, r, library, root, "music/Papa Roach/The Connection (2012)/12 Vinyl 01", "The Connection", "Papa Roach", connection, 2)

	// Two folders of one release split by track number share their id and sit side by side
	const split = "aaaaaaaa-0000-4000-8000-000000000002"
	first := seedMatchedAlbum(t, r, library, root, "music/Xatar/415 (2012)/01 - Album", "Nr.415", "Xatar", split, 2)
	second := seedMatchedAlbum(t, r, library, root, "music/Xatar/415 (2012)/02 - Premium Edition", "Nr.415", "Xatar", split, 2)

	const locked = "aaaaaaaa-0000-4000-8000-000000000003"
	lockedLoose := seedMatchedAlbum(t, r, library, root, "music/Metallica", "72 Seasons", "Metallica", locked, 3)
	lockedReal := seedMatchedAlbum(t, r, library, root, "music/Metallica/72 Seasons (2023)", "72 Seasons", "Metallica", locked, 2)
	if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_locked = TRUE WHERE id = $1`, lockedLoose); err != nil {
		t.Fatal(err)
	}

	r.healCollectionFolderMatches(context.Background(), library, quietLogger())

	type row struct {
		title, status string
		release       *string
	}
	read := func(id uuid.UUID) row {
		var got row
		if err := r.deps.DB.QueryRow(`SELECT title, metadata_status, musicbrainz_id FROM media WHERE id = $1`, id).
			Scan(&got.title, &got.status, &got.release); err != nil {
			t.Fatalf("read album: %v", err)
		}
		return got
	}

	if got := read(loose); got.release != nil || got.title != "Wiz Khalifa" || got.status != "pending" {
		t.Errorf("the loose tracks are %+v, want the folder name with no catalog id", got)
	}
	for _, kept := range []struct {
		name string
		id   uuid.UUID
	}{{"the real album", real}, {"the album above a vinyl rip", album}, {"the vinyl rip", vinyl},
		{"the first half of a split release", first}, {"the second half", second},
		{"a locked album", lockedLoose}, {"the album below a locked one", lockedReal}} {
		if got := read(kept.id); got.release == nil || got.status != "matched" {
			t.Errorf("%s came out as %+v, want its match untouched", kept.name, got)
		}
	}
}

func TestAlbumReplacementUsesTrackArtistAndFolderYear(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	const track = "music/Artist/Local Title (1991)/Disc 1/01.mp3"
	id := insertMedia(t, r, library, "Catalog Title", "music", track)
	if _, err := r.deps.DB.Exec(`UPDATE media SET album_artist='Catalog Artist', release_date='2022-01-01' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.deps.DB.Exec(`UPDATE media_files SET artist='Tagged Artist' WHERE media_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, track)
	saved, err := r.buildAlbumQuery(t.Context(), library, id, path, false)
	if err != nil || saved.Album != "Catalog Title" || saved.Artist != "Catalog Artist" || saved.Year == nil || *saved.Year != 2022 {
		t.Fatalf("ordinary lookup %+v, %v", saved, err)
	}
	fresh, err := r.buildAlbumQuery(t.Context(), library, id, path, true)
	if err != nil || fresh.Album != "Local Title" || fresh.Artist != "Tagged Artist" || fresh.Year == nil || *fresh.Year != 1991 {
		t.Fatalf("replacement lookup %+v, %v", fresh, err)
	}
}
