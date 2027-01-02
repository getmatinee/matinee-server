// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for NFO files written by Kodi, Jellyfin, Emby and Plex

package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/getmatinee/matinee-server/internal/models"
)

func utf16LE(text string) []byte {
	out := []byte{0xFF, 0xFE}
	for _, unit := range utf16.Encode([]rune(text)) {
		out = append(out, byte(unit), byte(unit>>8))
	}
	return out
}

func TestASidecarReadsWhateverEncodingItWasSavedIn(t *testing.T) {
	const movie = `<movie><title>Amélie</title><studio>Canal+ & UGC</studio></movie>`
	latin1 := strings.NewReplacer("é", "\xe9").Replace(movie)
	cases := []struct {
		name string
		data []byte
	}{
		{"plain UTF-8", []byte(`<?xml version="1.0" encoding="UTF-8"?>` + movie)},
		{"UTF-8 behind a byte order mark", append([]byte{0xEF, 0xBB, 0xBF}, []byte(`<?xml version="1.0" encoding="utf-8"?>`+movie)...)},
		{"declared ISO-8859-1", []byte(`<?xml version="1.0" encoding="ISO-8859-1" standalone="yes"?>` + latin1)},
		{"declared Windows-1252", []byte(`<?xml version='1.0' encoding='windows-1252'?>` + latin1)},
		{"UTF-8 bytes under an ISO-8859-1 declaration", []byte(`<?xml version="1.0" encoding="ISO-8859-1"?>` + movie)},
		{"Windows bytes that state no encoding", []byte(latin1)},
		{"Windows bytes under a UTF-8 declaration", []byte(`<?xml version="1.0" encoding="UTF-8"?>` + latin1)},
		{"UTF-16 with its byte order mark", utf16LE(`<?xml version="1.0" encoding="UTF-16"?>` + movie)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			docs, err := decodeNFO[titleNFO](c.data)
			if err != nil || len(docs) != 1 {
				t.Fatalf("read %d documents: %v", len(docs), err)
			}
			if docs[0].Title != "Amélie" {
				t.Errorf("title = %q, want Amélie", docs[0].Title)
			}
			if len(docs[0].Studios) != 1 || docs[0].Studios[0] != "Canal+ & UGC" {
				t.Errorf("studios = %q, want the name with its stray ampersand", docs[0].Studios)
			}
		})
	}
	if _, err := decodeNFO[titleNFO]([]byte("RELEASE NOTES\nno markup here")); err == nil {
		t.Error("a text without a document read as a sidecar")
	}
}

func TestTheRatingsBlockOutranksThePlainRating(t *testing.T) {
	cases := []struct {
		name      string
		inner     string
		rating    float64
		votes     int
		hasRating bool
	}{
		{"the default entry of the block", `<ratings><rating name="themoviedb" max="10"><value>6.1</value></rating><rating name="imdb" max="10" default="true"><value>7.7</value><votes>121,637</votes></rating></ratings><rating>1.0</rating>`, 7.7, 121637, true},
		{"the first entry where none is marked", `<ratings><rating name="imdb"><value>8.2</value><votes>10</votes></rating><rating name="tmdb"><value>5</value></rating></ratings>`, 8.2, 10, true},
		{"a value on another scale", `<ratings><rating name="tomatometerallcritics" max="100" default="true"><value>77</value></rating></ratings>`, 7.7, 0, true},
		{"the plain elements of a file without a block", `<rating>6.5</rating><votes>42</votes>`, 6.5, 42, true},
		{"an empty block falls back to the plain rating", `<ratings></ratings><rating>6.5</rating>`, 6.5, 0, true},
		{"no rating at all", `<title>x</title>`, 0, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			docs, err := decodeNFO[titleNFO]([]byte("<movie>" + c.inner + "</movie>"))
			if err != nil {
				t.Fatal(err)
			}
			d := titleNFOToDetails(&docs[0], false)
			if (d.Rating != nil) != c.hasRating {
				t.Fatalf("rating = %v, want one: %v", d.Rating, c.hasRating)
			}
			if !c.hasRating {
				return
			}
			if diff := *d.Rating - c.rating; diff > 0.001 || diff < -0.001 {
				t.Errorf("rating = %v, want %v", *d.Rating, c.rating)
			}
			votes := 0
			if d.RatingVotes != nil {
				votes = *d.RatingVotes
			}
			if votes != c.votes {
				t.Errorf("votes = %d, want %d", votes, c.votes)
			}
		})
	}
}

func TestAnIDIsReadOnlyWhereItsProviderIsStated(t *testing.T) {
	cases := []struct {
		name             string
		inner            string
		series           bool
		imdb, tmdb, tvdb string
	}{
		{"provider tags", `<imdbid>tt0113277</imdbid><tmdbid>949</tmdbid>`, false, "tt0113277", "949", ""},
		{"a uniqueid per provider", `<uniqueid type="imdb">tt0113277</uniqueid><uniqueid type="tmdb" default="true">949</uniqueid><uniqueid type="tvdb">77</uniqueid>`, true, "tt0113277", "949", "77"},
		{"the attributes of an id element", `<id IMDB="tt0113277" TMDB="949" TVDB="77">77</id>`, true, "tt0113277", "949", "77"},
		{"an id element whose text is an IMDb id", `<id>tt0113277</id>`, false, "tt0113277", "", ""},
		{"a bare number names no provider", `<id>949</id>`, false, "", "", ""},
		{"the tag Jellyfin writes for a show", `<imdb_id>tt0903747</imdb_id>`, true, "tt0903747", "", ""},
		{"a uniqueid outranks the id element", `<id IMDB="tt0000001"/><uniqueid type="imdb">tt0113277</uniqueid>`, false, "tt0113277", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			docs, err := decodeNFO[titleNFO]([]byte("<movie>" + c.inner + "</movie>"))
			if err != nil {
				t.Fatal(err)
			}
			got := titleNFOIDs(&docs[0], c.series)
			if got.IMDB != c.imdb || got.TMDB != c.tmdb || got.TVDB != c.tvdb {
				t.Errorf("ids = %+v, want imdb %q tmdb %q tvdb %q", got, c.imdb, c.tmdb, c.tvdb)
			}
		})
	}
}

func TestATextNamesTheOneTitleItLinksTo(t *testing.T) {
	cases := []struct {
		name             string
		text             string
		series           bool
		imdb, tmdb, tvdb string
	}{
		{"an IMDb link in a release text", "Heat.1995.1080p\nhttps://www.imdb.com/title/tt0113277/\nenjoy", false, "tt0113277", "", ""},
		{"a link with a language prefix", "https://www.imdb.com/de/title/tt0113277/", false, "tt0113277", "", ""},
		{"the same title linked twice", "imdb.com/title/tt0113277 and IMDB.com/title/TT0113277/", false, "tt0113277", "", ""},
		{"two titles are a list", "imdb.com/title/tt0113277 imdb.com/title/tt0000002", false, "", "", ""},
		{"a film link at TMDB", "https://www.themoviedb.org/movie/949-heat", false, "", "949", ""},
		{"a series link does not name a film", "https://www.themoviedb.org/tv/1396", false, "", "", ""},
		{"a series by its links", "https://www.themoviedb.org/tv/1396 https://thetvdb.com/?tab=series&id=81189", true, "", "1396", "81189"},
		{"no link", "just words", false, "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := providerLinkIDs(c.text, c.series)
			if got.IMDB != c.imdb || got.TMDB != c.tmdb || got.TVDB != c.tvdb {
				t.Errorf("ids = %+v, want imdb %q tmdb %q tvdb %q", got, c.imdb, c.tmdb, c.tvdb)
			}
		})
	}
}

// Kodi identifies a title by the link behind the document, so the link names the title here too and outlives a rewrite
func TestACombinationFileKeepsTheLinkBehindItsDocument(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "Heat.nfo")
	const link = "https://www.imdb.com/title/tt0113277/"
	if err := os.WriteFile(nfoPath, []byte("<movie><title>Heat</title></movie>\n"+link+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	details, err := parseMovieNFO(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	if details.IMDBID == nil || *details.IMDBID != "tt0113277" {
		t.Fatalf("imdb id = %v, want the one the link names", details.IMDBID)
	}
	if err := writeMovieNFO(nfoPath, &MovieDetails{TitleDetails: TitleDetails{Title: "Heat", Overview: "Thieves."}}, ProviderIDs{IMDB: "tt0113277"}, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	text := readText(t, nfoPath)
	if !strings.HasSuffix(strings.TrimSpace(text), link) {
		t.Errorf("the link behind the document is gone:\n%s", text)
	}
	if again, err := parseMovieNFO(nfoPath); err != nil || again.Overview != "Thieves." {
		t.Errorf("the rewritten file reads %+v: %v", again, err)
	}
}

func TestAFileThatHoldsNoDocumentStillNamesItsFilmByLink(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Heat.1995.mkv")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "Heat.1995.nfo"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("-=[ GROUP ]=-\nhttps://www.imdb.com/title/tt0113277/\n")
	details, _, err := LoadLocalMovieMetadata(dir, video)
	if err != nil || details == nil {
		t.Fatalf("a release text with one link read as %v: %v", details, err)
	}
	if details.Title != "" || details.IMDBID == nil || *details.IMDBID != "tt0113277" {
		t.Errorf("details = %+v, want nothing but the linked id", details.TitleDetails)
	}
	write("-=[ GROUP ]=-\nno links at all\n")
	if details, _, err := LoadLocalMovieMetadata(dir, video); details != nil || err == nil {
		t.Errorf("a text without a link read as %v with error %v, want the parse error", details, err)
	}
}

func TestSidecarIDsPickTheTitleAtTheProvider(t *testing.T) {
	dir := t.TempDir()
	writeMovieNFOFixture(t, dir, "<title>A Name No Search Finds</title><tmdbid>42</tmdbid>")
	fetch := func(trust bool) (*MovieDetails, error) {
		called := false
		f := &MetadataFetcher{
			tmdb:     stubTMDBMovieServer(t, &called),
			settings: models.MetadataSettings{ProviderPriority: []string{"tmdb"}, MatchStrictness: "strict"},
		}
		if !trust {
			f.StoredTitleIDs = ProviderIDs{TMDB: "23"}
		}
		details, _, _, err := f.FetchMovieMetadata("A Name No Search Finds", nil, filepath.Join(dir, "film.mkv"))
		return details, err
	}
	details, err := fetch(true)
	if err != nil || details.Overview != "Remote overview." {
		t.Fatalf("with a trusted sidecar id the fetch gave %+v: %v", details, err)
	}
	if details, err := fetch(false); details != nil || err == nil {
		t.Errorf("a failed lookup of the stored id reused the conflicting NFO: %+v, %v", details, err)
	}
}

// With local metadata not preferred the merge starts from the sidecar, and its TMDB id must not end up as the key of the provider that matched
func TestTheKeyOfAMatchIsTheProvidersOwn(t *testing.T) {
	showDir := writeTVShowNFOFixture(t, "<title>My Curated Show</title><tmdbid>123</tmdbid>")
	tvdbCalls := 0
	f := &MetadataFetcher{
		tvdb:     stubTVDBWithPoster(t, &tvdbCalls),
		settings: models.MetadataSettings{ProviderPriority: []string{"local", "tvdb"}, MatchStrictness: "normal"},
	}
	details, provider, _, err := f.FetchTVMetadata("Gap Show", nil, showDir)
	if err != nil {
		t.Fatal(err)
	}
	columns := assignedColumns(t, updateWithIDs(details.IDs(provider)))
	if columns["tvdb_id"] != 7 || columns["tmdb_id"] != 123 {
		t.Errorf("ids = %v, want tvdb 7 from the match and tmdb 123 from the sidecar", columns)
	}
}

func TestSeasonNamesTravelThroughTheShowSidecar(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "tvshow.nfo")
	if err := os.WriteFile(nfoPath, []byte(`<tvshow><title>Fargo</title><namedseason number="1">Minnesota</namedseason><namedseason number="9" source="kodi">Never Aired</namedseason></tvshow>`), 0o644); err != nil {
		t.Fatal(err)
	}
	details, err := ParseTVShowNFO(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	if details.SeasonNames[1] != "Minnesota" || details.SeasonNames[9] != "Never Aired" {
		t.Fatalf("season names = %v", details.SeasonNames)
	}
	meta := NFOMeta{SeasonNames: map[int]string{1: "North Dakota", 2: "Sioux Falls"}}
	if err := writeTVShowNFO(nfoPath, &TVDetails{TitleDetails: TitleDetails{Title: "Fargo"}}, ProviderIDs{}, ArtworkPaths{}, meta); err != nil {
		t.Fatal(err)
	}
	text := readText(t, nfoPath)
	for _, want := range []string{
		`<namedseason number="1">North Dakota</namedseason>`,
		`<namedseason number="2">Sioux Falls</namedseason>`,
		`<namedseason number="9" source="kodi">Never Aired</namedseason>`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in:\n%s", want, text)
		}
	}
	meta.Mode = IdentityNFO
	if err := writeTVShowNFO(nfoPath, &TVDetails{TitleDetails: TitleDetails{Title: "Another Show"}}, ProviderIDs{}, ArtworkPaths{}, meta); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readText(t, nfoPath), "Never Aired") {
		t.Error("a season name of the old identity outlived a new one")
	}
}

func TestATrailerIsReadAndWrittenInTheFormKodiPlays(t *testing.T) {
	read := []struct{ element, want string }{
		{"plugin://plugin.video.youtube/play/?video_id=2GfZl4kuVNI", "https://www.youtube.com/watch?v=2GfZl4kuVNI"},
		{"plugin://plugin.video.youtube/?action=play_video&videoid=2GfZl4kuVNI", "https://www.youtube.com/watch?v=2GfZl4kuVNI"},
		{"https://youtu.be/2GfZl4kuVNI", "https://www.youtube.com/watch?v=2GfZl4kuVNI"},
		{"https://vimeo.com/123456", "https://vimeo.com/123456"},
		{"/trailers/heat.mkv", ""},
	}
	for _, c := range read {
		if got := trailerWebAddress(c.element); got != c.want {
			t.Errorf("trailerWebAddress(%q) = %q, want %q", c.element, got, c.want)
		}
	}
	const kodi = "plugin://plugin.video.youtube/play/?video_id=2GfZl4kuVNI"
	kept := []struct {
		name    string
		prev    []string
		trailer string
		exact   bool
		want    []string
	}{
		{"a web address becomes the add-on call", nil, "https://www.youtube.com/watch?v=2GfZl4kuVNI", false, []string{kodi}},
		{"another site stays a web address", nil, "https://vimeo.com/123456", false, []string{"https://vimeo.com/123456"}},
		{"a file that lists the trailer first keeps its list", []string{kodi, "https://vimeo.com/9"}, "https://youtu.be/2GfZl4kuVNI", false, []string{kodi, "https://vimeo.com/9"}},
		{"another trailer replaces the list", []string{"https://vimeo.com/9"}, "https://youtu.be/2GfZl4kuVNI", false, []string{kodi}},
		{"a row without a trailer keeps the file's", []string{"https://vimeo.com/9"}, "", false, []string{"https://vimeo.com/9"}},
		{"a new identity drops the file's", []string{"https://vimeo.com/9"}, "", true, nil},
	}
	for _, c := range kept {
		t.Run(c.name, func(t *testing.T) {
			if got := keptTrailers(c.prev, c.trailer, c.exact); strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("trailers = %q, want %q", got, c.want)
			}
		})
	}
	docs, err := decodeNFO[titleNFO]([]byte("<movie><trailer>/local.mkv</trailer><trailer>" + kodi + "</trailer></movie>"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titleNFOToDetails(&docs[0], false).SidecarTrailer; got != "https://www.youtube.com/watch?v=2GfZl4kuVNI" {
		t.Errorf("sidecar trailer = %q, want the first one that is a web address", got)
	}
}

func ratingEntries(block *nfoRatings) []string {
	if block == nil {
		return nil
	}
	var entries []string
	for _, r := range block.Ratings {
		entry := r.Name + "=" + r.Value + "/" + r.Max
		if r.Votes != "" {
			entry += " votes " + r.Votes
		}
		if nfoBool(r.Default) {
			entry += " default"
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestTheRatingOfTheRowGetsItsOwnEntryInTheBlock(t *testing.T) {
	imdb := nfoRating{Name: "imdb", Max: "10", Default: "true", Value: "7.7", Votes: "100"}
	rotten := nfoRating{Name: "tomatometerallcritics", Max: "100", Value: "83"}
	cases := []struct {
		name   string
		prev   *nfoRatings
		rating string
		votes  string
		mode   NFOWriteMode
		want   []string
	}{
		{"a file without a block gains one", nil, "7.4", "250", FillNFO, []string{"default=7.4/10 votes 250 default"}},
		{"a default entry that agrees with the row stands", &nfoRatings{Ratings: []nfoRating{imdb, rotten}}, "7.7", "999", FillNFO, []string{"imdb=7.7/10 votes 100 default", "tomatometerallcritics=83/100"}},
		{"a row that disagrees becomes the default beside the others", &nfoRatings{Ratings: []nfoRating{imdb, rotten}}, "7.4", "", FillNFO, []string{"imdb=7.7/10 votes 100", "tomatometerallcritics=83/100", "default=7.4/10 default"}},
		{"the row's own entry follows the row", &nfoRatings{Ratings: []nfoRating{{Name: "default", Max: "10", Default: "true", Value: "7.4"}, rotten}}, "6.9", "12", FillNFO, []string{"default=6.9/10 votes 12 default", "tomatometerallcritics=83/100"}},
		{"an empty row keeps the block when filling", &nfoRatings{Ratings: []nfoRating{imdb}}, "", "", FillNFO, []string{"imdb=7.7/10 votes 100 default"}},
		{"a rating cleared in the editor drops the row's entry only", &nfoRatings{Ratings: []nfoRating{{Name: "default", Max: "10", Default: "true", Value: "7.4"}, rotten}}, "", "", EditedNFO, []string{"tomatometerallcritics=83/100"}},
		{"a new identity starts the block over", &nfoRatings{Ratings: []nfoRating{imdb, rotten}}, "5.5", "", IdentityNFO, []string{"default=5.5/10 default"}},
		{"nothing to write leaves no block", nil, "", "", FillNFO, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ratingEntries(mergedRatings(c.prev, c.rating, c.votes, c.mode))
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("block = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnIDElementFollowsTheRowWhereItNamesAProvider(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "tvshow.nfo")
	if err := os.WriteFile(nfoPath, []byte(`<tvshow><title>Old</title><id TVDB="7">7</id><imdb_id>tt0000007</imdb_id></tvshow>`), 0o644); err != nil {
		t.Fatal(err)
	}
	ids := ProviderIDs{TVDB: "81189", IMDB: "tt0903747"}
	if err := writeTVShowNFO(nfoPath, &TVDetails{TitleDetails: TitleDetails{Title: "Breaking Bad"}}, ids, ArtworkPaths{}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	text := readText(t, nfoPath)
	if !strings.Contains(text, `<id TVDB="81189">7</id>`) {
		t.Errorf("the id element does not carry the id of the row and its own text:\n%s", text)
	}
	if !strings.Contains(text, `<imdb_id>tt0903747</imdb_id>`) {
		t.Errorf("the show tag of Jellyfin kept an old id:\n%s", text)
	}
	if err := writeTVShowNFO(nfoPath, &TVDetails{TitleDetails: TitleDetails{Title: "Breaking Bad"}}, ids, ArtworkPaths{}, NFOMeta{Mode: IdentityNFO}); err != nil {
		t.Fatal(err)
	}
	if text := readText(t, nfoPath); !strings.Contains(text, `<id TVDB="81189"></id>`) {
		t.Errorf("a number without a provider outlived a new identity:\n%s", text)
	}
}

func TestTheAddDateOfASidecarIsATimeThatHasPassed(t *testing.T) {
	future := time.Now().Add(48 * time.Hour).UTC().Format(nfoDateAddedLayout)
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"the layout Jellyfin and Matinee write, read as UTC", "2019-03-04 21:15:09", "2019-03-04T21:15:09Z"},
		{"a time with a zone", "2019-03-04T21:15:09+02:00", "2019-03-04T19:15:09Z"},
		{"a time without a zone", "2019-03-04T21:15:09", "2019-03-04T21:15:09Z"},
		{"a bare day", "2019-03-04", "2019-03-04T00:00:00Z"},
		{"a time that has not come", future, ""},
		{"no time at all", "yesterday", ""},
		{"nothing", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ""
			if added := parseDateAdded(c.value); added != nil {
				got = added.Format(time.RFC3339)
			}
			if got != c.want {
				t.Errorf("parseDateAdded(%q) = %q, want %q", c.value, got, c.want)
			}
		})
	}
	local := time.Date(2019, 3, 4, 23, 15, 9, 0, time.FixedZone("CEST", 2*3600))
	if got := dateAddedValue(local); got != "2019-03-04 21:15:09" {
		t.Errorf("a local time is written as %q, want it in UTC", got)
	}
}

func TestMovieNFOBelongsToTheOnlyFilmOfItsFolder(t *testing.T) {
	make := func(names ...string) string {
		t.Helper()
		dir := t.TempDir()
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("<movie><title>x</title></movie>"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	cases := []struct {
		name  string
		files []string
		stem  string
		want  string
	}{
		{"one film", []string{"Heat.mkv", "movie.nfo"}, "Heat", "movie.nfo"},
		{"one film beside its own sidecar", []string{"Heat.mkv", "movie.nfo", "Heat.nfo"}, "Heat", "movie.nfo"},
		{"a film in parts with a sample and a trailer", []string{"Heat - part1.mkv", "Heat - part2.mkv", "sample.mkv", "Heat-trailer.mkv", "movie.nfo"}, "Heat - part1", "movie.nfo"},
		{"two films share a folder", []string{"Heat.mkv", "Ronin.mkv", "movie.nfo", "Ronin.nfo"}, "Ronin", "Ronin.nfo"},
		{"two films and only the shared file", []string{"Heat.mkv", "Ronin.mkv", "movie.nfo"}, "Heat", ""},
		{"no sidecar", []string{"Heat.mkv"}, "Heat", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := make(c.files...)
			got := FindMovieNFO(dir, c.stem)
			if got != "" {
				got = filepath.Base(got)
			}
			if got != c.want {
				t.Errorf("FindMovieNFO = %q, want %q", got, c.want)
			}
		})
	}
}

func TestTheAlbumArtistIsReadFromTheElementEachToolUses(t *testing.T) {
	cases := []struct {
		name  string
		inner string
		want  string
	}{
		{"the credits Kodi writes", `<artistdesc>Simon / Garfunkel</artistdesc><albumArtistCredits><artist>Paul Simon</artist><musicBrainzArtistID>x</musicBrainzArtistID></albumArtistCredits><albumArtistCredits><artist>Art Garfunkel</artist></albumArtistCredits><artist>Someone Else</artist>`, "Paul Simon, Art Garfunkel"},
		{"the description Kodi writes beside them", `<artistdesc>Simon and Garfunkel</artistdesc><artist>Track Artist</artist>`, "Simon and Garfunkel"},
		{"the album artist of Jellyfin and Emby", `<artist>Guest One</artist><artist>Guest Two</artist><albumartist>The Band</albumartist>`, "The Band"},
		{"the artist of an older file", `<artist>The Band</artist>`, "The Band"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := writeFixture(t, "album.nfo", "<album><title>T</title>"+c.inner+"</album>")
			data, err := ParseAlbumNFO(path)
			if err != nil {
				t.Fatal(err)
			}
			if data.Details.Artist != c.want {
				t.Errorf("album artist = %q, want %q", data.Details.Artist, c.want)
			}
		})
	}
}

func TestAnAlbumRewriteKeepsTheCreditOfKodiWhileItHolds(t *testing.T) {
	const kodi = `<album><title>Bookends</title><artistdesc>Paul Simon / Art Garfunkel</artistdesc>` +
		`<albumArtistCredits><artist>Paul Simon</artist><musicBrainzArtistID>mb-simon</musicBrainzArtistID></albumArtistCredits>` +
		`<albumArtistCredits><artist>Art Garfunkel</artist><musicBrainzArtistID>mb-garfunkel</musicBrainzArtistID></albumArtistCredits>` +
		`<premiered>1968-04-03</premiered><track><position>1</position><title>Bookends Theme</title><musicBrainzTrackID>mb-track</musicBrainzTrackID></track></album>`
	released := time.Date(1968, time.April, 3, 0, 0, 0, 0, time.UTC)
	tracks := []AlbumTrack{{Position: 1, Title: "Bookends Theme", DurationSeconds: 32}}
	write := func(t *testing.T, artist string, mode NFOWriteMode) string {
		t.Helper()
		path := writeFixture(t, "album.nfo", kodi)
		details := &AlbumDetails{Title: "Bookends", Artist: artist, ReleaseDate: &released}
		if err := writeAlbumNFO(path, details, StoredAlbumIDs{}, ArtworkPaths{}, tracks, NFOMeta{Mode: mode}); err != nil {
			t.Fatal(err)
		}
		return readText(t, path)
	}
	same := write(t, "Paul Simon, Art Garfunkel", FillNFO)
	for _, want := range []string{"mb-simon", "mb-garfunkel", "<artistdesc>Paul Simon / Art Garfunkel</artistdesc>", "mb-track", "<premiered>1968-04-03</premiered>"} {
		if !strings.Contains(same, want) {
			t.Errorf("a rewrite with the same credit lost %s:\n%s", want, same)
		}
	}
	other := write(t, "Simon & Garfunkel", EditedNFO)
	if strings.Contains(other, "mb-simon") || !strings.Contains(other, "<albumArtistCredits><artist>Simon &amp; Garfunkel</artist></albumArtistCredits>") && !strings.Contains(other, "<artist>Simon &amp; Garfunkel</artist>") {
		t.Errorf("the credit of Kodi did not follow the album artist of the row:\n%s", other)
	}
	if !strings.Contains(other, "<artistdesc>Simon &amp; Garfunkel</artistdesc>") {
		t.Errorf("the description of Kodi did not follow the album artist of the row:\n%s", other)
	}
	if read, err := ParseAlbumNFO(writeFixture(t, "album.nfo", other)); err != nil || read.Details.Artist != "Simon & Garfunkel" {
		t.Errorf("the rewritten file reads the artist as %q: %v", read.Details.Artist, err)
	}
}

func TestAnArtistSidecarIsReadInEitherSpelling(t *testing.T) {
	dir := t.TempDir()
	if ReadArtistSidecar(dir) != nil {
		t.Fatal("an empty folder read as a sidecar")
	}
	if err := os.WriteFile(filepath.Join(dir, "Folder.JPG"), []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if sidecar := ReadArtistSidecar(dir); sidecar == nil || filepath.Base(sidecar.Portrait) != "Folder.JPG" {
		t.Fatalf("a folder with only a picture read as %+v", sidecar)
	}
	cases := []struct {
		name string
		body string
		want ArtistDetails
	}{
		{"the file Kodi writes", `<artist><name>Daft Punk</name><musicBrainzArtistID>mb-1</musicBrainzArtistID><genre>Electronic</genre><genre>House</genre><formed>Paris, 1993</formed><disbanded>2021</disbanded><biography>Two robots.</biography></artist>`,
			ArtistDetails{Name: "Daft Punk", MusicBrainzID: "mb-1", Genre: "Electronic, House", FormedYear: 1993, Biography: "Two robots."}},
		{"the file Jellyfin and Emby write", `<artist><title>Daft Punk</title><musicbrainzartistid>mb-2</musicbrainzartistid><audiodbartistid>111</audiodbartistid><formed>1993-01-01</formed><biography>Two robots.</biography></artist>`,
			ArtistDetails{Name: "Daft Punk", MusicBrainzID: "mb-2", AudioDBID: "111", FormedYear: 1993, Biography: "Two robots."}},
		{"a person", `<artist><name>Nina Simone</name><born>1933-02-21</born><died>21 April 2003</died></artist>`,
			ArtistDetails{Name: "Nina Simone", BornYear: 1933, DiedYear: 2003}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := os.WriteFile(artistNFOPath(dir), []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			sidecar := ReadArtistSidecar(dir)
			if sidecar == nil || sidecar.Details != c.want {
				t.Errorf("read %+v, want %+v", sidecar, c.want)
			}
		})
	}
}

func TestAnArtistSidecarFillsOrWinsByTheLibrarySetting(t *testing.T) {
	provider := ArtistDetails{Biography: "From the provider.", FormedYear: 1990, Country: "FR"}
	local := ArtistDetails{Biography: "From the file.", FormedYear: 1993, MusicBrainzID: "mb-1"}
	filled := provider.withSidecar(local, false)
	if filled.Biography != "From the provider." || filled.FormedYear != 1990 || filled.MusicBrainzID != "mb-1" || filled.Country != "FR" {
		t.Errorf("a sidecar that only fills gave %+v", filled)
	}
	won := provider.withSidecar(local, true)
	if won.Biography != "From the file." || won.FormedYear != 1993 || won.Country != "FR" {
		t.Errorf("a preferred sidecar gave %+v", won)
	}
}

func TestAnArtistSidecarIsWrittenForBothFamiliesOfTools(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Daft Punk")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	portrait := filepath.Join(dir, "folder.jpg")
	old := `<artist><name>Daft Punk</name><formed>Paris, 1993</formed><mood>Energetic</mood>` +
		`<album><title>Homework</title><year>1997</year><musicbrainzreleasegroupid>rg-1</musicbrainzreleasegroupid></album>` +
		`<album><title>Alive 1997</title><year>2001</year></album></artist>`
	if err := os.WriteFile(artistNFOPath(dir), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := ArtistFolder{Dir: dir, Albums: []ArtistAlbum{{Title: "Discovery", Year: 2001}, {Title: "Homework", Year: 1997}}}
	details := ArtistDetails{MusicBrainzID: "mb-1", AudioDBID: "111", Biography: "Two robots.", FormedYear: 1993, Genre: "Electronic"}
	if err := writeArtistNFO(folder, "Daft Punk", details, portrait); err != nil {
		t.Fatal(err)
	}
	text := readText(t, artistNFOPath(dir))
	for _, want := range []string{
		"<name>Daft Punk</name>", "<title>Daft Punk</title>",
		"<musicBrainzArtistID>mb-1</musicBrainzArtistID>", "<musicbrainzartistid>mb-1</musicbrainzartistid>",
		"<audiodbartistid>111</audiodbartistid>", "<biography>Two robots.</biography>",
		"<formed>Paris, 1993</formed>", "<genre>Electronic</genre>", "<thumb>folder.jpg</thumb>",
		"<mood>Energetic</mood>", "rg-1", "<title>Discovery</title>", "<title>Alive 1997</title>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in:\n%s", want, text)
		}
	}
	if strings.Count(text, "<title>Homework</title>") != 1 {
		t.Errorf("an album of the library is listed twice:\n%s", text)
	}
	if again := ReadArtistSidecar(dir); again == nil || again.Details.Biography != "Two robots." || again.Details.FormedYear != 1993 {
		t.Errorf("the written file reads back as %+v", again)
	}
}

func TestAnEpisodeDocumentLosesItsEndNumberOnceEachEpisodeHasItsOwn(t *testing.T) {
	path := writeFixture(t, "Show - S01E01-E02.nfo",
		`<episodedetails><title>Two Parter</title><season>1</season><episode>1</episode><episodenumberend>2</episodenumberend><art><poster>/stills/e1.jpg</poster></art></episodedetails>`)
	episodes, err := ReadEpisodeNFO(path)
	if err != nil || len(episodes) != 1 || episodes[0].EpisodeEnd != "2" || episodes[0].Poster != "/stills/e1.jpg" {
		t.Fatalf("read %+v: %v", episodes, err)
	}
	sidecars := []EpisodeSidecar{
		{Details: EpisodeDetails{Name: "Part One", SeasonNumber: 1, EpisodeNumber: 1}},
		{Details: EpisodeDetails{Name: "Part Two", SeasonNumber: 1, EpisodeNumber: 2}},
	}
	if err := WriteEpisodeNFO(path, "Show", sidecars, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	text := readText(t, path)
	if strings.Contains(text, "episodenumberend") {
		t.Errorf("the end number stayed although each episode has a document:\n%s", text)
	}
	if strings.Count(text, "<episodedetails>") != 2 || !strings.Contains(text, "<poster>/stills/e1.jpg</poster>") {
		t.Errorf("want two documents and the art of the old one:\n%s", text)
	}
}
