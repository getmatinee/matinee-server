// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for reading and writing NFO files against a real database

package metadata

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

func seedTitle(t *testing.T, db *sql.DB, mediaType string) uuid.UUID {
	t.Helper()
	mediaID := uuid.New()
	if _, err := db.Exec(`INSERT INTO media (id, title, media_type) VALUES ($1, 'Placeholder', $2)`, mediaID, mediaType); err != nil {
		t.Fatal(err)
	}
	return mediaID
}

func castNames(t *testing.T, db *sql.DB, mediaID uuid.UUID) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT p.name || '=' || mc.character FROM media_cast mc JOIN people p ON p.id = mc.person_id
		WHERE mc.media_id = $1 ORDER BY mc.cast_order`, mediaID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestASidecarBringsItsCertificationAndCastIntoTheCatalog(t *testing.T) {
	db := dbtest.Open(t)
	apply := &ApplyContext{Context: context.Background(), DB: db}
	known := uuid.New()
	if _, err := db.Exec(`INSERT INTO people (id, tmdb_person_id, name) VALUES ($1, 1158, 'Al Pacino')`, known); err != nil {
		t.Fatal(err)
	}
	mediaID := seedTitle(t, db, "movie")
	details := &MovieDetails{TitleDetails: TitleDetails{
		Title: "Heat", Certification: "FSK 16", Keywords: []string{"heist"},
		Cast: []CastMember{{Name: "al pacino", Character: "Vincent Hanna", Order: 0}, {TMDBID: 380, Name: "Robert De Niro", Character: "Neil McCauley", Order: 1}, {Name: "Only In The File", Order: 2}},
	}}
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	var label string
	var age int
	if err := db.QueryRow(`SELECT certification, certification_age FROM media WHERE id = $1`, mediaID).Scan(&label, &age); err != nil {
		t.Fatal(err)
	}
	if label != "FSK 16" || age != 16 {
		t.Errorf("certification stored as %q, age %d, and Kids mode filters on the age", label, age)
	}
	want := []string{"Al Pacino=Vincent Hanna", "Robert De Niro=Neil McCauley", "Only In The File="}
	if got := castNames(t, db, mediaID); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("cast = %v, want %v", got, want)
	}
	var people int
	if err := db.QueryRow(`SELECT COUNT(*) FROM people WHERE name IN ('Al Pacino', 'al pacino')`).Scan(&people); err != nil || people != 1 {
		t.Errorf("%d people named Al Pacino, want the one the catalog already had: %v", people, err)
	}

	details.Cast = []CastMember{{Name: "Someone Else"}}
	details.Certification = ""
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if got := castNames(t, db, mediaID); len(got) != 3 || got[0] != want[0] {
		t.Errorf("a stored cast was replaced by a sidecar: %v", got)
	}
	if err := db.QueryRow(`SELECT certification FROM media WHERE id = $1`, mediaID).Scan(&label); err != nil || label != "FSK 16" {
		t.Errorf("a sidecar without a certification changed the stored one to %q: %v", label, err)
	}

	details.Certifications = map[string]string{"DE": "12"}
	details.Certification = "FSK 16"
	apply.Settings.CertificationCountry = "DE"
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT certification FROM media WHERE id = $1`, mediaID).Scan(&label); err != nil || label != "12" {
		t.Errorf("certification = %q, want the provider's table when the merge kept it: %v", label, err)
	}
}

func TestTheMovieSidecarIsWrittenFromTheRow(t *testing.T) {
	db := dbtest.Open(t)
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "Heat (1995).mkv")
	mediaID := seedTitle(t, db, "movie")
	fileID := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_files (id, media_id, file_path, video_codec, audio_codec, width, height, duration_seconds) VALUES ($1, $2, 'movies/Heat (1995)/Heat (1995).mkv', 'hevc', 'eac3', 3840, 1600, 10200)`, fileID, mediaID)
	exec(`INSERT INTO media_audio_tracks (media_file_id, track_index, language, codec, channels) VALUES ($1, 0, 'deu', 'eac3', '5.1')`, fileID)
	exec(`INSERT INTO media_subtitle_tracks (media_file_id, track_index, language) VALUES ($1, 0, 'deu')`, fileID)
	exec(`INSERT INTO media_subtitle_tracks (media_file_id, track_index, language, source_path) VALUES ($1, 1, 'eng', 'movies/Heat (1995)/Heat (1995).en.srt')`, fileID)

	apply := &ApplyContext{Context: context.Background(), DB: db, WriteNFO: true}
	apply.Settings.CertificationCountry = "DE"
	details := &MovieDetails{TitleDetails: TitleDetails{
		ID: "949", Title: "Heat", Overview: "The plot.", Keywords: []string{"heist"}, Genres: []string{"Crime"},
		Certifications: map[string]string{"DE": "16"}, Cast: []CastMember{{TMDBID: 1158, Name: "Al Pacino", Character: "Vincent Hanna"}},
	}}
	details.Tagline = "A Los Angeles crime saga"
	if err := apply.ApplyMovieDetails(mediaID, mediaPath, details, "tmdb"); err != nil || len(apply.Warnings) != 0 {
		t.Fatal(err, apply.Warnings)
	}
	nfoPath := filepath.Join(dir, "Heat (1995).nfo")
	out := readText(t, nfoPath)
	for _, want := range []string{
		"<plot>The plot.</plot>", "<tagline>A Los Angeles crime saga</tagline>", "<mpaa>16</mpaa>", "<genre>Crime</genre>", "<tag>Heist</tag>",
		"<name>Al Pacino</name>", "<role>Vincent Hanna</role>", "<tmdbid>1158</tmdbid>", `<uniqueid type="tmdb" default="true">949</uniqueid>`,
		"<codec>hevc</codec>", "<durationinseconds>10200</durationinseconds>", "<channels>6</channels>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sidecar lacks %s:\n%s", want, out)
		}
	}
	if strings.Count(out, "<subtitle>") != 1 {
		t.Errorf("a subtitle file beside the video was written as a stream of it:\n%s", out)
	}

	exec(`UPDATE media SET overview = NULL, tagline = NULL WHERE id = $1`, mediaID)
	if err := WriteTitleNFOFromDB(context.Background(), db, mediaID, mediaPath, ArtworkPaths{}, FillNFO); err != nil {
		t.Fatal(err)
	}
	if out := readText(t, nfoPath); !strings.Contains(out, "<plot>The plot.</plot>") {
		t.Errorf("a rewrite that is no edit dropped the plot the file held:\n%s", out)
	}
	if err := WriteTitleNFOFromDB(context.Background(), db, mediaID, mediaPath, ArtworkPaths{}, EditedNFO); err != nil {
		t.Fatal(err)
	}
	out = readText(t, nfoPath)
	if strings.Contains(out, "<plot>") || strings.Contains(out, "<outline>") {
		t.Errorf("the overview cleared in the editor is still in the file:\n%s", out)
	}
	if !strings.Contains(out, "<tagline>A Los Angeles crime saga</tagline>") {
		t.Errorf("the editor has no tagline field, yet its save dropped the tagline:\n%s", out)
	}
}

func TestTheSeasonAirDateOfTheProviderIsStoredOnce(t *testing.T) {
	db := dbtest.Open(t)
	mediaID, seriesID, seasonID := seedTitle(t, db, "tv_series"), uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID); err != nil {
		t.Fatal(err)
	}
	stored := func() time.Time {
		t.Helper()
		var airDate sql.NullTime
		if err := db.QueryRow(`SELECT air_date FROM tv_seasons WHERE id = $1`, seasonID).Scan(&airDate); err != nil {
			t.Fatal(err)
		}
		return airDate.Time
	}
	first := time.Date(2008, time.January, 20, 0, 0, 0, 0, time.UTC)
	other := time.Date(2011, time.April, 17, 0, 0, 0, 0, time.UTC)
	apply := &ApplyContext{Context: context.Background(), DB: db}
	show := func(airDate time.Time) *TVDetails {
		return &TVDetails{TitleDetails: TitleDetails{Title: "Show"}, Seasons: []SeasonInfo{{SeasonNumber: 1, AirDate: &airDate}}}
	}
	if err := apply.ApplyTVDetails(mediaID, t.TempDir(), show(first), "tmdb"); err != nil {
		t.Fatal(err)
	}
	if got := stored(); !got.Equal(first) {
		t.Fatalf("season air date = %v, want the provider's %v", got, first)
	}
	if err := apply.ApplyTVDetails(mediaID, t.TempDir(), show(other), "tmdb"); err != nil {
		t.Fatal(err)
	}
	if got := stored(); !got.Equal(first) {
		t.Errorf("a stored season air date was replaced by %v", got)
	}
	apply.NewIdentity = true
	if err := apply.ApplyTVDetails(mediaID, t.TempDir(), show(other), "tmdb"); err != nil {
		t.Fatal(err)
	}
	if got := stored(); !got.Equal(other) {
		t.Errorf("a new identity kept the season air date of the old one, %v", got)
	}
}

func TestEpisodesThatShareAFileShareOneSidecar(t *testing.T) {
	ctx := ApplyContext{Context: context.Background(), DB: dbtest.Open(t)}
	firstID := seedEpisode(t, ctx, "Pilot, part one", "Plot one")
	fileID, secondID := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := ctx.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_files (id, media_id, file_path, video_codec, width, height)
		SELECT $1, ser.media_id, 'show/S01E01-E02.mkv', 'h264', 1920, 1080
		FROM tv_episodes e JOIN tv_seasons s ON s.id = e.season_id JOIN tv_series ser ON ser.id = s.series_id WHERE e.id = $2`, fileID, firstID)
	exec(`INSERT INTO tv_episodes (id, season_id, episode_number, title, overview, media_file_id)
		SELECT $1, season_id, 2, 'Pilot, part two', 'Plot two', $2 FROM tv_episodes WHERE id = $3`, secondID, fileID, firstID)
	exec(`UPDATE tv_episodes SET media_file_id = $2 WHERE id = $1`, firstID, fileID)

	episodePath := filepath.Join(t.TempDir(), "S01E01-E02.mkv")
	rating := 8.1
	if err := WriteEpisodeNFOFromDB(ctx.Context, ctx.DB, secondID, episodePath, "", &rating, FillNFO); err != nil {
		t.Fatal(err)
	}
	docs := readEpisodeNFOs(strings.TrimSuffix(episodePath, ".mkv") + ".nfo")
	if len(docs) != 2 {
		t.Fatalf("%d documents, want both episodes of the file", len(docs))
	}
	if docs[0].Episode != "1" || docs[0].Title != "Pilot, part one" || docs[0].Plot != "Plot one" || docs[0].Rating != "" || docs[0].ShowTitle != "Show" {
		t.Errorf("first episode written as %+v", docs[0])
	}
	if docs[1].Episode != "2" || docs[1].Title != "Pilot, part two" || docs[1].Plot != "Plot two" || docs[1].Rating != "8.1" {
		t.Errorf("second episode written as %+v", docs[1])
	}
	for i, doc := range docs {
		if doc.FileInfo == nil || len(doc.FileInfo.StreamDetails.Video) != 1 || doc.FileInfo.StreamDetails.Video[0].Height != "1080" {
			t.Errorf("document %d lacks the streams of the file: %+v", i, doc.FileInfo)
		}
	}
}

func TestASidecarBringsItsAddDateAndTrailerIntoTheCatalog(t *testing.T) {
	db := dbtest.Open(t)
	apply := &ApplyContext{Context: context.Background(), DB: db}
	mediaID := seedTitle(t, db, "movie")
	added := time.Date(2019, time.March, 4, 21, 15, 9, 0, time.UTC)
	details := &MovieDetails{TitleDetails: TitleDetails{Title: "Heat", DateAdded: &added, SidecarTrailer: "https://www.youtube.com/watch?v=file"}}
	stored := func() (time.Time, string) {
		t.Helper()
		var created time.Time
		var trailer sql.NullString
		if err := db.QueryRow(`SELECT created_at, trailer_url FROM media WHERE id = $1`, mediaID).Scan(&created, &trailer); err != nil {
			t.Fatal(err)
		}
		return created, trailer.String
	}
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if created, trailer := stored(); !created.Equal(added) || trailer != "https://www.youtube.com/watch?v=file" {
		t.Fatalf("stored add date %v and trailer %q, want both from the sidecar", created, trailer)
	}

	details.DateAdded = nil
	details.Trailer = "https://www.youtube.com/watch?v=provider"
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if created, trailer := stored(); !created.Equal(added) || trailer != "https://www.youtube.com/watch?v=provider" {
		t.Errorf("after a provider answer the row holds %v and %q, want the add date kept and the provider's trailer", created, trailer)
	}

	details.Trailer = ""
	if err := apply.ApplyMovieDetails(mediaID, filepath.Join(t.TempDir(), "Heat.mkv"), details, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if _, trailer := stored(); trailer != "https://www.youtube.com/watch?v=provider" {
		t.Errorf("a sidecar trailer replaced the provider's with %q", trailer)
	}
}

func TestSeasonNamesOfTheShowSidecarFillSeasonsWithoutAName(t *testing.T) {
	seed := func(t *testing.T) (*ApplyContext, uuid.UUID) {
		t.Helper()
		db := dbtest.Open(t)
		mediaID, seriesID := seedTitle(t, db, "tv_series"), uuid.New()
		if _, err := db.Exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID); err != nil {
			t.Fatal(err)
		}
		for number, title := range map[int]any{1: nil, 2: "Season 2", 3: "From season.nfo"} {
			if _, err := db.Exec(`INSERT INTO tv_seasons (id, series_id, season_number, title) VALUES ($1, $2, $3, $4)`, uuid.New(), seriesID, number, title); err != nil {
				t.Fatal(err)
			}
		}
		return &ApplyContext{Context: context.Background(), DB: db}, mediaID
	}
	titles := func(t *testing.T, apply *ApplyContext, mediaID uuid.UUID) string {
		t.Helper()
		rows, err := apply.DB.Query(`
			SELECT COALESCE(ts.title, '') FROM tv_seasons ts JOIN tv_series tv ON ts.series_id = tv.id
			WHERE tv.media_id = $1 ORDER BY ts.season_number`, mediaID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(names, "|")
	}
	show := &TVDetails{
		TitleDetails: TitleDetails{Title: "Show"},
		Seasons:      []SeasonInfo{{SeasonNumber: 1, Name: "Provider One"}, {SeasonNumber: 2, Name: "Season 2"}},
		SeasonNames:  map[int]string{1: "Sidecar One", 2: "Sidecar Two", 3: "Sidecar Three", 4: "No Such Season", 2014: "Season 2014"},
	}
	cases := []struct {
		name        string
		preferLocal bool
		want        string
	}{
		{"the provider names a season first where local metadata is not preferred", false, "Provider One|Sidecar Two|From season.nfo"},
		{"the sidecar names it first where local metadata is preferred", true, "Sidecar One|Sidecar Two|From season.nfo"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			apply, mediaID := seed(t)
			apply.Settings.PreferLocal = c.preferLocal
			if err := apply.ApplyTVDetails(mediaID, t.TempDir(), show, "tmdb"); err != nil {
				t.Fatal(err)
			}
			if got := titles(t, apply, mediaID); got != c.want {
				t.Errorf("season titles = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnArtistFolderFeedsTheStoredArtistAndGetsItsSidecar(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	root := t.TempDir()
	libraryID := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'Music', 'music')`, libraryID)
	exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, 'music')`, libraryID)
	album := func(artist, title, track string, year int) {
		t.Helper()
		mediaID := uuid.New()
		exec(`INSERT INTO media (id, library_id, title, media_type, album_artist, release_date) VALUES ($1, $2, $3, 'music', $4, $5)`,
			mediaID, libraryID, title, artist, time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC))
		exec(`INSERT INTO media_files (id, media_id, file_path) VALUES ($1, $2, $3)`, uuid.New(), mediaID, track)
	}
	album("Daft Punk", "Homework", "music/Daft Punk/Homework/01.flac", 1997)
	album("daft punk", "Discovery", "music/Daft Punk/Discovery/CD1/01.flac", 2001)
	album("Daft Punk", "Loose Album", "music/Loose Album/01.flac", 2013)
	album("Daft Punk", "On A Sampler Shelf", "music/Compilations/On A Sampler Shelf/01.flac", 2005)
	artistDir := filepath.Join(root, "music", "Daft Punk")
	for _, dir := range []string{artistDir, filepath.Join(root, "music", "Compilations")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	folders, err := ArtistFolders(ctx, db, root, "Daft Punk")
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || folders[0].Dir != artistDir || len(folders[0].Albums) != 2 {
		t.Fatalf("artist folders = %+v, want the one folder named after the artist with its two albums", folders)
	}

	if err := os.WriteFile(artistNFOPath(artistDir), []byte(`<artist><name>Daft Punk</name><biography>From the file.</biography><formed>1993</formed><mood>Energetic</mood></artist>`), 0o644); err != nil {
		t.Fatal(err)
	}
	portrait := filepath.Join(artistDir, "folder.jpg")
	if err := os.WriteFile(portrait, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	provider := &ArtistDetails{Biography: "From the provider.", Country: "FR", AudioDBID: "111"}
	sidecars := ArtistSidecars{MediaRoot: root, Write: true}
	if err := StoreArtist(ctx, db, "", "Daft Punk", "en", provider, sidecars); err != nil {
		t.Fatal(err)
	}
	stored, err := LoadStoredArtist(ctx, db, "Daft Punk")
	if err != nil || stored == nil {
		t.Fatalf("stored artist = %v: %v", stored, err)
	}
	if stored.Biography != "From the provider." || stored.FormedYear != 1993 || stored.ThumbPath != portrait || stored.LookupLanguage != "en" {
		t.Errorf("stored %+v, want the provider's text, the year of the file and the picture of the folder", stored)
	}
	text := readText(t, artistNFOPath(artistDir))
	for _, want := range []string{"<biography>From the provider.</biography>", "<audiodbartistid>111</audiodbartistid>", "<mood>Energetic</mood>", "<title>Homework</title>", "<title>Discovery</title>", "<thumb>folder.jpg</thumb>"} {
		if !strings.Contains(text, want) {
			t.Errorf("the written sidecar lacks %s:\n%s", want, text)
		}
	}
	if fileExists(artistNFOPath(filepath.Join(root, "music", "Compilations"))) {
		t.Error("a folder that is not named after the artist got an artist sidecar")
	}

	if err := os.WriteFile(artistNFOPath(artistDir), []byte(`<artist><name>Daft Punk</name><biography>Edited by hand.</biography></artist>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SyncArtistSidecars(ctx, db, "Daft Punk", ArtistSidecars{MediaRoot: root, PreferLocal: true}); err != nil {
		t.Fatal(err)
	}
	if stored, _ := LoadStoredArtist(ctx, db, "Daft Punk"); stored == nil || stored.Biography != "Edited by hand." || stored.Country != "FR" || stored.LookupLanguage != "en" {
		t.Errorf("after a re-read the artist is %+v, want the text of the file with the rest of the row untouched", stored)
	}
	if text := readText(t, artistNFOPath(artistDir)); strings.Contains(text, "<title>Homework</title>") {
		t.Errorf("a re-read that must not write changed the sidecar:\n%s", text)
	}
}

func TestChangingMovieIdentityIsAtomicAndDiscardsMissingFields(t *testing.T) {
	db := dbtest.Open(t)
	id := seedTitle(t, db, "movie")
	apply := ApplyContext{DB: db, Context: t.Context(), NewIdentity: true}
	if _, err := db.Exec(`UPDATE media SET title='Wrong', overview='Old plot', poster_url='auto.jpg', backdrop_url='chosen.jpg', backdrop_chosen=TRUE, tmdb_id=101, tvdb_id=202, imdb_id='tt0000001', certification='6', certification_age=6, rating_average=7, rating_count=101, release_date='1984-01-01' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	next := &MovieDetails{TitleDetails: TitleDetails{Title: "Correct", ID: "tt0000002", Keywords: []string{"science fiction"}}}
	restore := dbtest.FailWrites(t, db, "media_keywords", "INSERT")
	err := apply.ApplyMovieDetails(id, "movie.mkv", next, "omdb")
	restore()
	if err == nil {
		t.Fatal("expected failed keyword insert")
	}
	var previous bool
	if err := db.QueryRow(`SELECT title='Wrong' AND tmdb_id=101 AND overview='Old plot' FROM media WHERE id=$1`, id).Scan(&previous); err != nil || !previous {
		t.Fatalf("failed apply changed title or identity: %v", err)
	}
	if err := apply.ApplyMovieDetails(id, "movie.mkv", next, "omdb"); err != nil {
		t.Fatal(err)
	}
	var clean bool
	if err := db.QueryRow(`SELECT title='Correct' AND imdb_id='tt0000002' AND tmdb_id IS NULL AND tvdb_id IS NULL AND overview IS NULL AND rating_average IS NULL AND rating_count=0 AND release_date IS NULL AND poster_url IS NULL AND backdrop_url='chosen.jpg' AND certification IS NULL AND certification_age IS NULL FROM media WHERE id=$1`, id).Scan(&clean); err != nil || !clean {
		t.Fatalf("mixed identities or lost custom artwork: %v", err)
	}
}
