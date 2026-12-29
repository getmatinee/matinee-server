// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for grouping sibling disc folders into one album and for the folder hints an audiobook takes from its directory names

package scanner

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestDiscDirPattern(t *testing.T) {
	cases := []struct {
		name string
		disc int
		ok   bool
	}{
		{"CD1", 1, true},
		{"Disc 02", 2, true},
		{"Digital Media 01", 1, true},
		{"digital.media.2", 2, true},
		{"Digital_Media 3", 3, true},
		{"DVD 1", 1, true},
		{"Vinyl 2", 2, true},
		{"Cassette 3", 3, true},
		{"Media 01", 0, false},
		{"Digital 01", 0, false},
		{"CDX", 0, false},
		{"Bonus", 0, false},
	}
	for _, c := range cases {
		disc, ok := metadata.MatchDiscDir(c.name)
		if c.ok != ok {
			t.Errorf("MatchDiscDir(%q) matched=%v, want %v", c.name, ok, c.ok)
			continue
		}
		if c.ok && disc != c.disc {
			t.Errorf("MatchDiscDir(%q) disc = %d, want %d", c.name, disc, c.disc)
		}
	}
}

func TestDiscSuffixBase(t *testing.T) {
	cases := []struct {
		name string
		base string
		disc int
		ok   bool
	}{
		{"Album CD1", "Album", 1, true},
		{"Album (CD2)", "Album", 2, true},
		{"Album Disc 1", "Album", 1, true},
		{"Album - Disk 03", "Album", 3, true},
		{"Album.CD.2", "Album", 2, true},
		{"Album [Disc 2]", "Album", 2, true},
		{"Album Digital Media 2", "Album", 2, true},
		{"Album DVD 1", "Album", 1, true},
		{"Album (Vinyl 2)", "Album", 2, true},
		{"Album Media 2", "", 0, false},
		{"CD1", "", 0, false},
		{"Disc 2", "", 0, false},
		{"Album", "", 0, false},
		{"Album [2CD]", "", 0, false},
		{"Discovery 1", "", 0, false},
		{"Album 2", "", 0, false},
	}
	for _, c := range cases {
		base, disc, ok := discSuffixBase(c.name)
		if base != c.base || disc != c.disc || ok != c.ok {
			t.Errorf("discSuffixBase(%q) = (%q, %d, %v), want (%q, %d, %v)", c.name, base, disc, ok, c.base, c.disc, c.ok)
		}
	}
}

func TestPerDiscTitle(t *testing.T) {
	cases := []struct {
		existing string
		title    string
		want     bool
	}{
		{"CD2", "Album", true},
		{"Disc 1", "Album", true},
		{"Digital Media 01", "Album", true},
		{"Album CD2", "Album", true},
		{"Album Digital Media 2", "Album", true},
		{"album (cd2)", "Album", true},
		{"Album CD2", "Other", false},
		{"Album", "Album", false},
		{"Deluxe Edition 2", "Album", false},
	}
	for _, c := range cases {
		if got := perDiscTitle(c.existing, c.title); got != c.want {
			t.Errorf("perDiscTitle(%q, %q) = %v, want %v", c.existing, c.title, got, c.want)
		}
	}
}

func TestMusicTagPrefix(t *testing.T) {
	tags := map[string]string{
		"LYRICS-XXX": "generic",
		"lyrics-eng": "english",
		"lyrics-deu": "  ",
		"title":      "nope",
	}
	if got := musicTagPrefix(tags, "lyrics-"); got != "english" {
		t.Errorf("musicTagPrefix = %q, want english (sorted-key deterministic)", got)
	}
	if got := musicTagPrefix(map[string]string{}, "lyrics-"); got != "" {
		t.Errorf("musicTagPrefix empty map = %q", got)
	}
}

func TestParseReplayGain(t *testing.T) {
	fl := func(v float64) *float64 { return &v }
	cases := []struct {
		in   string
		want *float64
	}{
		{"-8.97 dB", fl(-8.97)},
		{"+1.2 dB", fl(1.2)},
		{"0.00 dB", fl(0)},
		{"-3.5", fl(-3.5)},
		{"-6.1dB", fl(-6.1)},
		{"dB", nil},
		{"", nil},
		{"loud", nil},
	}
	for _, c := range cases {
		got := parseReplayGain(c.in)
		switch {
		case c.want == nil && got != nil:
			t.Errorf("parseReplayGain(%q) = %v, want nil", c.in, *got)
		case c.want != nil && got == nil:
			t.Errorf("parseReplayGain(%q) = nil, want %v", c.in, *c.want)
		case c.want != nil && got != nil && *got != *c.want:
			t.Errorf("parseReplayGain(%q) = %v, want %v", c.in, *got, *c.want)
		}
	}
}

func TestReadLyricsSidecar(t *testing.T) {
	dir := t.TempDir()
	track := filepath.Join(dir, "song.flac")
	lrc := filepath.Join(dir, "song.lrc")
	if got := metadata.ReadLyricsSidecar(track); got != "" {
		t.Errorf("missing sidecar = %q, want empty", got)
	}
	if err := os.WriteFile(lrc, []byte("[00:01.00]Hello\n[00:02.00]World\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := metadata.ReadLyricsSidecar(track); got != "[00:01.00]Hello\n[00:02.00]World" {
		t.Errorf("sidecar = %q", got)
	}
	big := make([]byte, metadata.MaxLyricsBytes+1)
	if err := os.WriteFile(lrc, big, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := metadata.ReadLyricsSidecar(track); got != "" {
		t.Errorf("oversized sidecar should be skipped, got %d bytes", len(got))
	}
}

func TestGroupSiblingDiscAlbums(t *testing.T) {
	unitKey := func(u musicAlbumUnit) string {
		key := u.title + "|" + u.dir
		var discs []int
		for disc := range u.discDirs {
			discs = append(discs, disc)
		}
		sort.Ints(discs)
		for _, disc := range discs {
			key += fmt.Sprintf("|%d:%s", disc, u.discDirs[disc])
		}
		return key
	}

	cases := []struct {
		name string
		dirs []string
		want []musicAlbumUnit
	}{
		{
			name: "suffix siblings merge, lowest disc is primary",
			dirs: []string{"/m/Album CD1", "/m/Album (CD2)"},
			want: []musicAlbumUnit{
				{dir: "/m/Album CD1", title: "Album", discDirs: map[int]string{2: "/m/Album (CD2)"}},
			},
		},
		{
			name: "disc-word siblings merge",
			dirs: []string{"/m/Album Disc 1", "/m/Album Disc 2"},
			want: []musicAlbumUnit{
				{dir: "/m/Album Disc 1", title: "Album", discDirs: map[int]string{2: "/m/Album Disc 2"}},
			},
		},
		{
			name: "digital media siblings merge",
			dirs: []string{"/m/Album Digital Media 1", "/m/Album Digital Media 2"},
			want: []musicAlbumUnit{
				{dir: "/m/Album Digital Media 1", title: "Album", discDirs: map[int]string{2: "/m/Album Digital Media 2"}},
			},
		},
		{
			name: "prefix-named sibling becomes primary",
			dirs: []string{"/m/Album", "/m/Album CD2"},
			want: []musicAlbumUnit{
				{dir: "/m/Album", title: "Album", discDirs: map[int]string{2: "/m/Album CD2"}},
			},
		},
		{
			name: "lone suffixed folder stays alone",
			dirs: []string{"/m/Greatest Hits CD1"},
			want: []musicAlbumUnit{
				{dir: "/m/Greatest Hits CD1", title: "Greatest Hits CD1"},
			},
		},
		{
			name: "different prefixes never merge",
			dirs: []string{"/m/AlbumX CD1", "/m/AlbumY CD2"},
			want: []musicAlbumUnit{
				{dir: "/m/AlbumX CD1", title: "AlbumX CD1"},
				{dir: "/m/AlbumY CD2", title: "AlbumY CD2"},
			},
		},
		{
			name: "different parents never merge",
			dirs: []string{"/a/Album CD1", "/b/Album CD2"},
			want: []musicAlbumUnit{
				{dir: "/a/Album CD1", title: "Album CD1"},
				{dir: "/b/Album CD2", title: "Album CD2"},
			},
		},
		{
			name: "disc number collision keeps folders separate",
			dirs: []string{"/m/Album CD1", "/m/Album cd 1"},
			want: []musicAlbumUnit{
				{dir: "/m/Album CD1", title: "Album CD1"},
				{dir: "/m/Album cd 1", title: "Album cd 1"},
			},
		},
		{
			name: "plain albums pass through",
			dirs: []string{"/m/One", "/m/Two"},
			want: []musicAlbumUnit{
				{dir: "/m/One", title: "One"},
				{dir: "/m/Two", title: "Two"},
			},
		},
		{
			name: "three discs merge into one unit",
			dirs: []string{"/m/Box CD1", "/m/Box CD2", "/m/Box CD3", "/m/Other"},
			want: []musicAlbumUnit{
				{dir: "/m/Box CD1", title: "Box", discDirs: map[int]string{2: "/m/Box CD2", 3: "/m/Box CD3"}},
				{dir: "/m/Other", title: "Other"},
			},
		},
	}

	for _, c := range cases {
		got := groupSiblingDiscAlbums(c.dirs)
		if len(got) != len(c.want) {
			t.Errorf("%s: got %d units, want %d (%v)", c.name, len(got), len(c.want), got)
			continue
		}
		wantKeys := map[string]struct{}{}
		for _, u := range c.want {
			wantKeys[unitKey(u)] = struct{}{}
		}
		for _, u := range got {
			if _, ok := wantKeys[unitKey(u)]; !ok {
				t.Errorf("%s: unexpected unit %+v", c.name, u)
			}
		}
	}
}

func TestArtistDirHint(t *testing.T) {
	roots := map[string]bool{
		"/media/music": true,
	}
	tests := []struct {
		albumDir string
		want     string
	}{
		{"/media/music/Sirenia/1977 (2023)", "Sirenia"},
		{"/media/music/Album Directly In Root", ""},
		{"/media/music/Metal and Rock/Sirenia/1977 (2023)", "Sirenia"},
	}
	for _, tt := range tests {
		if got := artistDirHint(tt.albumDir, roots); got != tt.want {
			t.Errorf("artistDirHint(%q) = %q, want %q", tt.albumDir, got, tt.want)
		}
	}
}

func TestTrimSeriesPrefix(t *testing.T) {
	tests := []struct {
		folder string
		series string
		want   string
	}{
		{"TKKG - 009 - Das Phantom", "TKKG", "009 - Das Phantom"},
		{"tkkg - 009 - Das Phantom", "TKKG", "009 - Das Phantom"},
		{"TKKG_009 - Das Phantom", "tkkg", "009 - Das Phantom"},
		{"Die drei ??? - 042 - Der Fluch", "Die drei ???", "042 - Der Fluch"},
		{"Globi 07 Im Zirkus", "Papa Moll", "Globi 07 Im Zirkus"},
		{"017 - Ohne Serie im Namen", "", "017 - Ohne Serie im Namen"},
	}
	for _, tt := range tests {
		if got := trimSeriesPrefix(tt.folder, tt.series); got != tt.want {
			t.Errorf("trimSeriesPrefix(%q, %q) = %q, want %q", tt.folder, tt.series, got, tt.want)
		}
	}
	// Folders spelling the series in another case must still expose the volume number the sort uses
	if n := metadata.AudiobookEpisodeNumber(trimSeriesPrefix("tkkg - 009 - Das Phantom", "TKKG")); n != 9 {
		t.Errorf("volume number = %d, want 9", n)
	}
}

func TestApplyBookSeriesFromFolders(t *testing.T) {
	r, library := newTestScanner(t, "audiobooks")
	roots := map[string]bool{"/media/books": true}
	read := func(mediaID uuid.UUID) (string, int) {
		var series sql.NullString
		var number sql.NullFloat64
		if err := r.deps.DB.QueryRow(`SELECT book_series, book_number FROM media WHERE id = $1`, mediaID).Scan(&series, &number); err != nil {
			t.Fatalf("read: %v", err)
		}
		return series.String, int(number.Float64)
	}

	// The number hides behind the series prefix of the folder name
	book := insertMedia(t, r, library, "Die Jagd nach dem Tresor", "audiobook", "books/TKKG/TKKG - 009 - Die Jagd nach dem Tresor/01.mp3")
	r.applyBookSeries(library, book, "/media/books/TKKG/TKKG - 009 - Die Jagd nach dem Tresor", roots)
	if series, number := read(book); series != "TKKG" || number != 9 {
		t.Errorf("got series %q number %d, want TKKG 9", series, number)
	}

	// Books straight under the library root belong to no series
	loose := insertMedia(t, r, library, "Der Hobbit", "audiobook", "books/Der Hobbit/01.mp3")
	r.applyBookSeries(library, loose, "/media/books/Der Hobbit", roots)
	if series, number := read(loose); series != "" || number != 0 {
		t.Errorf("a root-level book got series %q number %d, want none", series, number)
	}

	// Tags or a manual edit that came first are never clobbered
	edited := insertMedia(t, r, library, "Folge 3", "audiobook", "books/TKKG/TKKG - 012 - Folge 3/01.mp3")
	if _, err := r.deps.DB.Exec(`UPDATE media SET book_series = 'Hand picked', book_number = 42 WHERE id = $1`, edited); err != nil {
		t.Fatalf("seed: %v", err)
	}
	r.applyBookSeries(library, edited, "/media/books/TKKG/TKKG - 012 - Folge 3", roots)
	if series, number := read(edited); series != "Hand picked" || number != 42 {
		t.Errorf("existing values were overwritten: %q %d", series, number)
	}
}

// File tags and a cover on disk are offers the scan makes only to unlocked albums
func TestLockedAlbumKeepsCuratedMetadata(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	library.Paths = []models.LibraryPath{{Path: "music"}}
	r.deps.AssetURLFromPath = func(_, candidate string) *string {
		url := "/assets/" + candidate
		return &url
	}
	for _, album := range []string{"Curated", "Open"} {
		touch(t, root, "music/Artist/"+album+"/01.mp3")
		touch(t, root, "music/Artist/"+album+"/cover.jpg")
	}
	curated := insertMedia(t, r, library, "Curated", "music", "music/Artist/Curated/01.mp3")
	open := insertMedia(t, r, library, "Open", "music", "music/Artist/Open/01.mp3")
	if _, err := r.deps.DB.Exec(`
		UPDATE media SET metadata_locked = TRUE, poster_url = '/assets/admin.jpg', album_artist = 'Chosen Artist' WHERE id = $1
	`, curated); err != nil {
		t.Fatalf("lock: %v", err)
	}

	if err := r.scanMusicLibrary(context.Background(), library, jobLogger(func(string, string) {}), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}
	tags := []audioFileTags{{path: filepath.Join(root, "music/Artist/Curated/01.mp3"), album: "Tagged Title", albumArtist: "Tagged Artist"}}
	tracks := []musicTrackFile{{path: tags[0].path}}
	r.applyAlbumTags(t.Context(), library, curated, tracks, tags, map[string]knownMediaFile{})

	read := func(id uuid.UUID) (string, string, string) {
		var title string
		var poster, artist sql.NullString
		if err := r.deps.DB.QueryRow(`SELECT title, poster_url, album_artist FROM media WHERE id = $1`, id).Scan(&title, &poster, &artist); err != nil {
			t.Fatalf("read: %v", err)
		}
		return title, poster.String, artist.String
	}
	if title, poster, artist := read(curated); title != "Curated" || poster != "/assets/admin.jpg" || artist != "Chosen Artist" {
		t.Errorf("locked album became %q %q %q, want its curated values", title, poster, artist)
	}
	if _, poster, _ := read(open); poster != "/assets/cover.jpg" {
		t.Errorf("unlocked album poster = %q, want the cover from disk", poster)
	}
}

func TestLyricsSidecarChangedSince(t *testing.T) {
	dir := t.TempDir()
	track := filepath.Join(dir, "song.flac")
	lrc := filepath.Join(dir, "song.lrc")
	lastScan := time.Now().Add(-time.Hour)
	cases := []struct {
		name     string
		write    bool
		modTime  time.Time
		lastScan time.Time
		want     bool
	}{
		{"no sidecar", false, time.Time{}, lastScan, false},
		{"sidecar older than the scan", true, lastScan.Add(-time.Minute), lastScan, false},
		{"sidecar newer than the scan", true, lastScan.Add(time.Minute), lastScan, true},
		{"no previous scan", true, lastScan.Add(time.Minute), time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(lrc)
			if tc.write {
				if err := os.WriteFile(lrc, []byte("[00:01.00]Hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(lrc, tc.modTime, tc.modTime); err != nil {
					t.Fatal(err)
				}
			}
			if got := lyricsSidecarChangedSince(track, tc.lastScan); got != tc.want {
				t.Errorf("changed = %v, want %v", got, tc.want)
			}
		})
	}
}

func writeAlbumNFO(t *testing.T, root, dir, title, artist, releaseID string) {
	t.Helper()
	body := "<album>\n  <title>" + title + "</title>\n  <artist>" + artist + "</artist>\n" +
		"  <musicbrainzreleasegroupid>" + releaseID + "</musicbrainzreleasegroupid>\n</album>\n"
	if err := os.WriteFile(filepath.Join(root, dir, "album.nfo"), []byte(body), 0o644); err != nil {
		t.Fatalf("write album.nfo: %v", err)
	}
}

// Collection folders carry a sidecar for one of their albums, which would name the leftovers after a record they are not
func TestAlbumNFOInACollectionFolderIsIgnored(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	library.Paths = []models.LibraryPath{{Path: "music"}}
	const release = "78c4271f-a733-41e3-85bc-5cc7f38bc8dc"
	for _, track := range []string{"music/Wiz Khalifa/01.mp3", "music/Wiz Khalifa/02.mp3", "music/Wiz Khalifa/Rolling Papers (2011)/01.flac"} {
		touch(t, root, track)
	}
	writeAlbumNFO(t, root, "music/Wiz Khalifa", "Rolling Papers", "Wiz Khalifa", release)
	writeAlbumNFO(t, root, "music/Wiz Khalifa/Rolling Papers (2011)", "Rolling Papers", "Wiz Khalifa", release)

	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}

	rows, err := r.deps.DB.Query(`SELECT title, COALESCE(musicbrainz_id, '') FROM media WHERE library_id = $1 ORDER BY title`, library.ID)
	if err != nil {
		t.Fatalf("read albums: %v", err)
	}
	defer rows.Close()
	found := map[string]string{}
	for rows.Next() {
		var title, id string
		if err := rows.Scan(&title, &id); err != nil {
			t.Fatalf("scan album: %v", err)
		}
		found[title] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read albums: %v", err)
	}
	if id, ok := found["Wiz Khalifa"]; !ok || id != "" {
		t.Errorf("the loose tracks came out as %v, want the folder name with no catalog id", found)
	}
	if id := found["Rolling Papers"]; id != release {
		t.Errorf("the album folder lost its own sidecar, ids = %v", found)
	}
}

// Disc folders belong to the album above them, and a folder of artwork is not an album at all
func TestAlbumDirHoldsAlbums(t *testing.T) {
	r, _, root := newFilesystemScanner(t, "music")
	cases := []struct {
		name  string
		files []string
		dir   string
		want  bool
	}{
		{"an artist folder with loose tracks and an album folder",
			[]string{"a/Artist/01.mp3", "a/Artist/Album (2011)/01.mp3"}, "a/Artist", true},
		{"a plain album folder", []string{"b/Album/01.mp3"}, "b/Album", false},
		{"an album split across disc folders",
			[]string{"c/Album/CD1/01.mp3", "c/Album/CD2/01.mp3"}, "c/Album", false},
		{"an album folder with artwork beside it",
			[]string{"d/Album/01.mp3", "d/Album/artwork/cover.jpg"}, "d/Album", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, file := range tc.files {
				touch(t, root, file)
			}
			if got := r.albumDirHoldsAlbums(context.Background(), filepath.Join(root, tc.dir)); got != tc.want {
				t.Errorf("holds albums = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAudioScanPreservesConfirmedLyricsAnswers(t *testing.T) {
	r, library, _ := newFilesystemScanner(t, "music")
	album := insertMedia(t, r, library, "Lyrics", "music", "music/song.flac")
	for _, tc := range []struct{ name, text, source, local, wantText, wantSource string }{
		{"instrumental stays confirmed", "", "instrumental", "", "", "instrumental"},
		{"exported lyrics keep attribution", "saved words", "lrclib", "saved words", "saved words", "lrclib"},
		{"local edit wins", "saved words", "lrclib", "user words", "user words", "local"},
		{"missing sidecar keeps saved words", "saved words", "lrclib", "", "saved words", "lrclib"},
		{"unreadable sidecar keeps local words", "user words", "local", "", "user words", "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.deps.DB.Exec(`UPDATE media_files SET lyrics = $2, lyrics_source = $3 WHERE media_id = $1`, album, tc.text, tc.source); err != nil {
				t.Fatal(err)
			}
			if _, err := r.deps.DB.Exec(`UPDATE media_files SET `+localLyricsSQL(2)+` WHERE media_id = $1`, album, tc.local); err != nil {
				t.Fatal(err)
			}
			var text, source string
			if err := r.deps.DB.QueryRow(`SELECT COALESCE(lyrics, ''), COALESCE(lyrics_source, '') FROM media_files WHERE media_id = $1`, album).Scan(&text, &source); err != nil {
				t.Fatal(err)
			}
			if text != tc.wantText || source != tc.wantSource {
				t.Fatalf("stored lyrics = %q from %q, want %q from %q", text, source, tc.wantText, tc.wantSource)
			}
		})
	}
}

// An audiobook without a known author gets a sidecar without an artist, and a new server must still take its ids, narrator and series from it
func TestAnAlbumNFOWithoutAnArtistStillAppliesItsIdentity(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "audiobooks")
	library.Paths = []models.LibraryPath{{Path: "books"}}
	touch(t, root, "books/Der seltsame Wecker/01.mp3")
	body := `<album><title>Der seltsame Wecker</title><narrator>Oliver Rohrbeck</narrator><bookseries>Die drei Fragezeichen</bookseries>` +
		`<booknumber>12</booknumber><audibleasin>B00ABC</audibleasin></album>`
	if err := os.WriteFile(filepath.Join(root, "books/Der seltsame Wecker/album.nfo"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.scanMusicLibrary(context.Background(), library, quietLogger(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}
	var title, narrator, series, asin string
	var number float64
	if err := r.deps.DB.QueryRow(`
		SELECT title, COALESCE(narrator, ''), COALESCE(book_series, ''), COALESCE(audible_asin, ''), COALESCE(book_number, 0)
		FROM media WHERE library_id = $1`, library.ID).Scan(&title, &narrator, &series, &asin, &number); err != nil {
		t.Fatal(err)
	}
	if title != "Der seltsame Wecker" || narrator != "Oliver Rohrbeck" || series != "Die drei Fragezeichen" || asin != "B00ABC" || number != 12 {
		t.Errorf("stored title=%q narrator=%q series=%q asin=%q number=%v", title, narrator, series, asin, number)
	}
}
