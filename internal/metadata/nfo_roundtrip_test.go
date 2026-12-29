// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that reading and rewriting an NFO file loses nothing

package metadata

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeMovieNFO(nfoPath string, details *MovieDetails, ids ProviderIDs, art ArtworkPaths, meta NFOMeta) error {
	return writeTitleNFO(nfoPath, "movie", &details.TitleDetails, details.Runtime, ids, art, meta)
}

func writeTVShowNFO(nfoPath string, details *TVDetails, ids ProviderIDs, art ArtworkPaths, meta NFOMeta) error {
	return writeTitleNFO(nfoPath, "tvshow", &details.TitleDetails, nil, ids, art, meta)
}

func TestATitleSidecarReadsBackWhatWasWritten(t *testing.T) {
	released := time.Date(1995, time.December, 15, 0, 0, 0, 0, time.UTC)
	rating, votes, runtime := 8.3, 7400, 170
	imdb := "tt0113277"
	portrait := "https://image.example/pacino.jpg"
	written := TitleDetails{
		Title: "Heat", Overview: "A crew of thieves and the detective who hunts them.", ReleaseDate: &released,
		Genres: []string{"Crime", "Drama"}, Rating: &rating, RatingVotes: &votes,
	}
	written.Tagline = "A Los Angeles crime saga"
	written.Studios = []string{"Regency Enterprises", "Forward Pass"}
	meta := NFOMeta{
		Certification: "FSK 16",
		Keywords:      []string{"heist", "los angeles"},
		Cast: []CastMember{
			{TMDBID: 1158, Name: "Al Pacino", Character: "Vincent Hanna", Order: 0, ProfileURL: &portrait},
			{Name: "Local Extra", Character: "Bystander", Order: 1},
		},
		Streams: &NFOStreams{VideoCodec: "hevc", Width: 3840, Height: 1600, DurationSeconds: 10200,
			Audio: []NFOAudioStream{{Codec: "eac3", Language: "deu", Channels: "5.1(side)"}, {Codec: "aac", Language: "eng", Channels: "stereo"}}, Subtitles: []string{"deu", "eng"}},
	}
	ids := ProviderIDs{TMDB: "949", IMDB: imdb, TVDB: "1234"}
	wantCast := []CastMember{
		{TMDBID: 1158, Name: "Al Pacino", Character: "Vincent Hanna", Order: 0, ProfileURL: &portrait},
		{Name: "Local Extra", Character: "Bystander", Order: 1},
	}

	check := func(t *testing.T, got TitleDetails) {
		t.Helper()
		if got.Title != written.Title || got.Overview != written.Overview || got.Tagline != written.Tagline {
			t.Errorf("text read back as %q %q %q", got.Title, got.Overview, got.Tagline)
		}
		if got.ReleaseDate == nil || !got.ReleaseDate.Equal(released) || got.Rating == nil || *got.Rating != rating || got.RatingVotes == nil || *got.RatingVotes != votes {
			t.Errorf("date and rating read back as %v %v %v", got.ReleaseDate, got.Rating, got.RatingVotes)
		}
		if !reflect.DeepEqual(got.Genres, written.Genres) || !reflect.DeepEqual(got.Studios, written.Studios) || !reflect.DeepEqual(got.Keywords, meta.Keywords) {
			t.Errorf("lists read back as %v %v %v", got.Genres, got.Studios, got.Keywords)
		}
		if got.TMDBID != "949" || got.TVDBID != "1234" || got.IMDBID == nil || *got.IMDBID != imdb {
			t.Errorf("ids read back as %q %q %v", got.TMDBID, got.TVDBID, got.IMDBID)
		}
		if got.Certification != "FSK 16" {
			t.Errorf("certification read back as %q, and Kids mode filters on it", got.Certification)
		}
		if !reflect.DeepEqual(got.Cast, wantCast) {
			t.Errorf("cast read back as %+v", got.Cast)
		}
	}

	t.Run("movie", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "Heat (1995).nfo")
		details := &MovieDetails{TitleDetails: written, Runtime: &runtime}
		details.Director = "Michael Mann"
		details.Status = "Released"
		if err := writeMovieNFO(path, details, ids, ArtworkPaths{}, meta); err != nil {
			t.Fatal(err)
		}
		got, err := parseMovieNFO(path)
		if err != nil {
			t.Fatal(err)
		}
		check(t, got.TitleDetails)
		if got.Director != "Michael Mann" || got.Runtime == nil || *got.Runtime != runtime {
			t.Errorf("director and runtime read back as %q %v", got.Director, got.Runtime)
		}
		out := readText(t, path)
		for _, want := range []string{
			`<uniqueid type="tmdb" default="true">949</uniqueid>`, `<uniqueid type="imdb">tt0113277</uniqueid>`, `<uniqueid type="tvdb">1234</uniqueid>`,
			"<codec>hevc</codec>", "<width>3840</width>", "<height>1600</height>", "<durationinseconds>10200</durationinseconds>",
			"<channels>6</channels>", "<channels>2</channels>", "<language>deu</language>",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("movie sidecar lacks %s", want)
			}
		}
		if strings.Contains(out, "<status>") {
			t.Error("a movie sidecar carries a status, which only a show has")
		}
	})

	t.Run("show", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tvshow.nfo")
		details := &TVDetails{TitleDetails: written}
		details.Status = "Ended"
		details.Director = "Nobody"
		show := meta
		show.Streams = nil
		if err := writeTVShowNFO(path, details, ids, ArtworkPaths{}, show); err != nil {
			t.Fatal(err)
		}
		got, err := ParseTVShowNFO(path)
		if err != nil {
			t.Fatal(err)
		}
		check(t, got.TitleDetails)
		if got.Status != "Ended" {
			t.Errorf("status read back as %q", got.Status)
		}
		out := readText(t, path)
		if strings.Contains(out, "<director>") || strings.Contains(out, "<runtime>") || strings.Contains(out, "<fileinfo>") {
			t.Errorf("a show sidecar carries what only a movie has: %s", out)
		}
	})
}

// The web addresses are filled in below, since the comment check reads a double slash in a raw string as a comment
const foreignMovieTemplate = `<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<movie>
  <title>Heat</title>
  <originaltitle>Heat Original</originaltitle>
  <plot>The long plot.</plot>
  <outline>A short line of its own.</outline>
  <dateadded>2019-03-02 18:22:10</dateadded>
  <director tmdbid="638">Michael Mann</director>
  <director>Second Unit</director>
  <thumb aspect="poster" preview="{web}/w500/a.jpg">{web}/original/a.jpg</thumb>
  <thumb aspect="landscape">{web}/original/b.jpg</thumb>
  <thumb aspect="poster">folder.jpg</thumb>
  <fanart>
    <thumb preview="{web}/w780/c.jpg">{web}/original/c.jpg</thumb>
  </fanart>
  <tag>Favorites</tag>
  <set><name>Mann Collection</name></set>
  <actor>
    <name>Al Pacino</name>
    <role>Old role</role>
    <type>Actor</type>
    <sortorder>4</sortorder>
    <thumb>/config/metadata/People/A/Al Pacino/folder.jpg</thumb>
  </actor>
  <fileinfo>
    <streamdetails>
      <video>
        <codec>h264</codec>
        <micodec>avc1</micodec>
        <width>1280</width>
        <scantype>progressive</scantype>
      </video>
      <audio>
        <codec>ac3</codec>
        <default>True</default>
      </audio>
    </streamdetails>
  </fileinfo>
</movie>`

var foreignMovieNFO = strings.ReplaceAll(foreignMovieTemplate, "{web}", "https://image.example")

func TestARewriteLosesNothingAnotherToolWrote(t *testing.T) {
	path := writeFixture(t, "Heat (1995).nfo", foreignMovieNFO)
	details := &MovieDetails{TitleDetails: TitleDetails{Title: "Heat", Overview: "The row's plot."}}
	details.Director = "Michael Mann"
	meta := NFOMeta{
		DateAdded: time.Date(2026, time.December, 6, 9, 0, 0, 0, time.UTC),
		Keywords:  []string{"heist", "favorites"},
		Cast:      []CastMember{{TMDBID: 1158, Name: "Al Pacino", Character: "Vincent Hanna", Order: 0}},
		Streams:   &NFOStreams{VideoCodec: "hevc", Width: 3840, Height: 1600, Audio: []NFOAudioStream{{Codec: "eac3", Language: "deu", Channels: "6"}}},
	}
	art := ArtworkPaths{PosterPath: filepath.Join(filepath.Dir(path), "Heat (1995).poster.jpg"), BackdropPath: filepath.Join(filepath.Dir(path), "Heat (1995).backdrop.jpg")}
	for round := 1; round <= 2; round++ {
		if err := writeMovieNFO(path, details, ProviderIDs{TMDB: "949"}, art, meta); err != nil {
			t.Fatal(err)
		}
	}
	out := readText(t, path)
	for name, want := range map[string]string{
		"the plot of the row":               "<plot>The row&#39;s plot.</plot>",
		"an outline of its own":             "<outline>A short line of its own.</outline>",
		"the original title":                "<originaltitle>Heat Original</originaltitle>",
		"the date it was first added":       "<dateadded>2019-03-02 18:22:10</dateadded>",
		"the second director":               "<director>Second Unit</director>",
		"the first director's attribute":    `<director tmdbid="638">Michael Mann</director>`,
		"a remote poster with its preview":  `<thumb aspect="poster" preview="https://image.example/w500/a.jpg">https://image.example/original/a.jpg</thumb>`,
		"a thumb of another aspect":         `<thumb aspect="landscape">https://image.example/original/b.jpg</thumb>`,
		"the local poster in its own thumb": `<thumb aspect="poster">Heat (1995).poster.jpg</thumb>`,
		"the remote backdrop":               `<thumb preview="https://image.example/w780/c.jpg">https://image.example/original/c.jpg</thumb>`,
		"the local backdrop":                "Heat (1995).backdrop.jpg",
		"the owner's tag":                   "<tag>Favorites</tag>",
		"the keyword of the row":            "<tag>heist</tag>",
		"an unknown element":                "<name>Mann Collection</name>",
		"the actor's own portrait":          "<thumb>/config/metadata/People/A/Al Pacino/folder.jpg</thumb>",
		"the actor's type":                  "<type>Actor</type>",
		"the actor's role from the row":     "<role>Vincent Hanna</role>",
		"the actor's TMDB id":               "<tmdbid>1158</tmdbid>",
		"both order spellings":              "<order>0</order>\n    <sortorder>0</sortorder>",
		"the probed video codec":            "<codec>hevc</codec>",
		"a foreign video element":           "<micodec>avc1</micodec>",
		"another foreign video element":     "<scantype>progressive</scantype>",
		"a foreign audio element":           "<default>True</default>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the rewrite lost %s, wanted %s in\n%s", name, want, out)
		}
	}
	for name, gone := range map[string]string{
		"the stale codec":        "<codec>h264</codec>",
		"the stale width":        "<width>1280</width>",
		"the actor's old role":   "Old role",
		"a second tag of a kind": "<tag>favorites</tag>",
	} {
		if strings.Contains(out, gone) {
			t.Errorf("the rewrite kept %s", name)
		}
	}
	if n := strings.Count(out, "<actor>"); n != 1 {
		t.Errorf("%d actor elements, want 1", n)
	}
	if n := strings.Count(out, "<fanart>"); n != 1 {
		t.Errorf("%d fanart elements, want 1", n)
	}
}

func TestTheWriteModeDecidesWhatAnEmptyRowFieldMeans(t *testing.T) {
	const stored = `<movie><title>Old</title><originaltitle>Old Original</originaltitle><plot>Old plot</plot><outline>Old plot</outline>` +
		`<tagline>Old tagline</tagline><genre>Drama</genre><studio>Old Studio</studio><tag>old tag</tag>` +
		`<actor><name>Old Actor</name></actor><set><name>Kept</name></set></movie>`
	cases := []struct {
		name       string
		mode       NFOWriteMode
		kept, gone []string
	}{
		{name: "a sync that learned nothing keeps the file", mode: FillNFO,
			kept: []string{"Old plot</plot>", "Old plot</outline>", "Old tagline", "Drama", "Old Studio", "old tag", "Old Actor", "Old Original", "Kept"}},
		{name: "a field cleared in the editor is cleared in the file", mode: EditedNFO,
			kept: []string{"Old tagline", "Old Studio", "old tag", "Old Actor", "Old Original", "Kept"},
			gone: []string{"Old plot", "Drama"}},
		{name: "a new identity leaves nothing of the old title", mode: IdentityNFO,
			kept: []string{"Kept"},
			gone: []string{"Old plot", "Old tagline", "Drama", "Old Studio", "old tag", "Old Actor", "Old Original"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, "movie.nfo", stored)
			if err := writeMovieNFO(path, &MovieDetails{TitleDetails: TitleDetails{Title: "New"}}, ProviderIDs{}, ArtworkPaths{}, NFOMeta{Mode: tc.mode}); err != nil {
				t.Fatal(err)
			}
			out := readText(t, path)
			for _, want := range tc.kept {
				if !strings.Contains(out, want) {
					t.Errorf("lost %q in\n%s", want, out)
				}
			}
			for _, gone := range tc.gone {
				if strings.Contains(out, gone) {
					t.Errorf("kept %q in\n%s", gone, out)
				}
			}
		})
	}
}

func TestAFileWithSeveralEpisodesGetsOneDocumentEach(t *testing.T) {
	const stored = `<episodedetails><title>Part one</title><season>1</season><episode>1</episode><rating>7.5</rating><credits>Writer One</credits></episodedetails>
<episodedetails><title>Part two</title><plot>Stored plot two</plot><season>1</season><episode>2</episode><credits>Writer Two</credits></episodedetails>`
	path := writeFixture(t, "Show - S01E01-E02.nfo", stored)
	first := EpisodeSidecar{Details: EpisodeDetails{Name: "Pilot, part one", Overview: "Plot one", SeasonNumber: 1, EpisodeNumber: 1}}
	second := EpisodeSidecar{Details: EpisodeDetails{Name: "Pilot, part two", SeasonNumber: 1, EpisodeNumber: 2}, StillPath: filepath.Join(filepath.Dir(path), "second.jpg")}
	if err := WriteEpisodeNFO(path, "Show", []EpisodeSidecar{first, second}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	docs := readEpisodeNFOs(path)
	if len(docs) != 2 {
		t.Fatalf("%d documents in the sidecar, want one per episode:\n%s", len(docs), readText(t, path))
	}
	if docs[0].Title != "Pilot, part one" || docs[0].Episode != "1" || docs[0].Plot != "Plot one" || docs[0].Rating != "7.5" || len(docs[0].Thumbs) != 0 {
		t.Errorf("first document = %+v", docs[0])
	}
	if docs[1].Title != "Pilot, part two" || docs[1].Episode != "2" || docs[1].Plot != "Stored plot two" || localThumb(docs[1].Thumbs) != "second.jpg" {
		t.Errorf("second document = %+v", docs[1])
	}
	out := readText(t, path)
	if strings.Index(out, "Writer One") > strings.Index(out, "Writer Two") || !strings.Contains(out, "Writer One") {
		t.Errorf("the foreign elements left their episodes:\n%s", out)
	}

	if err := WriteEpisodeNFO(path, "Show", []EpisodeSidecar{second}, NFOMeta{Mode: EditedNFO}); err != nil {
		t.Fatal(err)
	}
	docs = readEpisodeNFOs(path)
	if len(docs) != 1 || docs[0].Episode != "2" || docs[0].Plot != "" || !strings.Contains(readText(t, path), "Writer Two") {
		t.Errorf("a file that holds episode 2 alone was written as %+v", docs)
	}
}

func TestASeasonSidecarKeepsTheArtOfAnotherTool(t *testing.T) {
	path := writeFixture(t, "season.nfo", `<season><title>Staffel 1</title><seasonnumber>1</seasonnumber><art><poster>old.jpg</poster><fanart>season-fanart.jpg</fanart></art></season>`)
	poster := filepath.Join(filepath.Dir(path), "season01-poster.jpg")
	if err := WriteSeasonNFO(path, SeasonNFOData{Title: "Staffel 1", SeasonNumber: 1}, ArtworkPaths{PosterPath: poster}, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	out := readText(t, path)
	if !strings.Contains(out, "<poster>season01-poster.jpg</poster>") || !strings.Contains(out, "<fanart>season-fanart.jpg</fanart>") {
		t.Errorf("season art written as\n%s", out)
	}
	data, err := ParseSeasonNFO(path)
	if err != nil || data.Poster != "season01-poster.jpg" {
		t.Errorf("poster read back as %+v, %v", data, err)
	}
}

func TestAnAlbumSidecarKeepsSeparateArtistsAndFollowsTheEditor(t *testing.T) {
	const stored = `<album><title>Collab</title><artist>First Act</artist><artist>Second Act</artist><albumartist>First Act</albumartist><albumartist>Second Act</albumartist>` +
		`<narrator>Old Narrator</narrator><review>Old review</review><thumb aspect="poster">https://image.example/cover.jpg</thumb><thumb>cover.jpg</thumb><mood>Calm</mood></album>`
	cases := []struct {
		name       string
		artist     string
		mode       NFOWriteMode
		kept, gone []string
	}{
		{name: "names that make up the stored credit stay apart", artist: "First Act, Second Act", mode: FillNFO,
			kept: []string{"<artist>First Act</artist>", "<artist>Second Act</artist>", "Old Narrator", "Old review", "https://image.example/cover.jpg", "<thumb>cover.jpg</thumb>", "Calm"}},
		{name: "another credit replaces the names", artist: "Someone Else", mode: FillNFO,
			kept: []string{"<artist>Someone Else</artist>", "<albumartist>Someone Else</albumartist>", "Calm"}, gone: []string{"First Act", "Second Act"}},
		{name: "a narrator cleared in the editor is cleared in the file", artist: "First Act, Second Act", mode: EditedNFO,
			kept: []string{"<artist>First Act</artist>", "<thumb>cover.jpg</thumb>", "Calm"}, gone: []string{"Old Narrator", "Old review"}},
		{name: "a new identity keeps only what Matinee does not manage", artist: "Someone Else", mode: IdentityNFO,
			kept: []string{"Calm"}, gone: []string{"First Act", "Old Narrator", "cover.jpg"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFixture(t, "album.nfo", stored)
			if err := writeAlbumNFO(path, &AlbumDetails{Title: "Collab", Artist: tc.artist}, StoredAlbumIDs{}, ArtworkPaths{}, nil, NFOMeta{Mode: tc.mode}); err != nil {
				t.Fatal(err)
			}
			out := readText(t, path)
			for _, want := range tc.kept {
				if !strings.Contains(out, want) {
					t.Errorf("lost %q in\n%s", want, out)
				}
			}
			for _, gone := range tc.gone {
				if strings.Contains(out, gone) {
					t.Errorf("kept %q in\n%s", gone, out)
				}
			}
		})
	}
}

func TestAnAlbumSidecarWithoutAnArtistStillReadsItsIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "album.nfo")
	details := &AlbumDetails{Title: "Die drei ???", Narrator: "Oliver Rohrbeck", Series: "Die drei ???", SeriesSequence: "12"}
	if err := writeAlbumNFO(path, details, StoredAlbumIDs{"audible": "B00ABC"}, ArtworkPaths{}, nil, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	data, err := ParseAlbumNFO(path)
	if err != nil {
		t.Fatal(err)
	}
	if data.Details.Title != details.Title || data.Details.Artist != "" || data.Details.Narrator != details.Narrator || data.Details.Series != details.Series ||
		data.Details.SeriesSequence != "12" || data.IDs["audible"] != "B00ABC" {
		t.Errorf("read back as %+v with ids %v", data.Details, data.IDs)
	}
}

func TestARatingKeepsItsDecimals(t *testing.T) {
	for rating, want := range map[float64]string{7.421: "7.421", 8: "8.0", 0: "0.0", 6.5: "6.5", 10: "10.0"} {
		if got := ratingValue(rating); got != want {
			t.Errorf("ratingValue(%v) = %q, want %q", rating, got, want)
		}
	}
}

// Jellyfin lists every track artist as artist and the credit of the album as albumartist
func TestTheAlbumArtistOfASidecarOutranksItsTrackArtists(t *testing.T) {
	const stored = `<album><title>Relax</title><artist>Allure</artist><artist>Andain</artist><artist>Blank &amp; Jones</artist><albumartist>Blank &amp; Jones</albumartist></album>`
	path := writeFixture(t, "album.nfo", stored)
	data, err := ParseAlbumNFO(path)
	if err != nil || data.Details.Artist != "Blank & Jones" {
		t.Fatalf("album artist read as %q, %v", data.Details.Artist, err)
	}
	if err := writeAlbumNFO(path, &AlbumDetails{Title: "Relax", Artist: "Blank & Jones"}, StoredAlbumIDs{}, ArtworkPaths{}, nil, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	out := readText(t, path)
	if strings.Count(out, "<artist>") != 3 || !strings.Contains(out, "<artist>Andain</artist>") || strings.Count(out, "<albumartist>") != 1 {
		t.Errorf("the track artists of the file were replaced by the album artist:\n%s", out)
	}
	if err := writeAlbumNFO(path, &AlbumDetails{Title: "Relax", Artist: "Someone Else"}, StoredAlbumIDs{}, ArtworkPaths{}, nil, NFOMeta{}); err != nil {
		t.Fatal(err)
	}
	if out := readText(t, path); strings.Contains(out, "Andain") || !strings.Contains(out, "<albumartist>Someone Else</albumartist>") {
		t.Errorf("another album artist kept the track artists of the old one:\n%s", out)
	}
}

func TestChannelCountReadsALayoutName(t *testing.T) {
	for layout, want := range map[string]string{
		"6": "6", "2": "2", "mono": "1", "stereo": "2", "5.1": "6", "5.1(side)": "6", "7.1": "8", "2.1": "3", "0": "", "": "", "quad": "", "unknown": "",
	} {
		if got := channelCount(layout); got != want {
			t.Errorf("channelCount(%q) = %q, want %q", layout, got, want)
		}
	}
}

func TestASidecarLabelOutranksTheCountryTableOnlyOnItsOwnSide(t *testing.T) {
	sidecar := TitleDetails{Title: "Local", Certification: "FSK 12", Cast: []CastMember{{Name: "From The File"}}}
	provider := TitleDetails{Title: "Remote", Certifications: map[string]string{"DE": "16"}}
	if merged := mergeTitleDetails(sidecar, provider); merged.Certification != "FSK 12" || merged.Certifications != nil || len(merged.Cast) != 1 {
		t.Errorf("with the sidecar preferred, merged = %q %v %v", merged.Certification, merged.Certifications, merged.Cast)
	}
	if merged := mergeTitleDetails(provider, sidecar); merged.Certifications["DE"] != "16" || len(merged.Cast) != 1 {
		t.Errorf("with the provider preferred, merged = %q %v %v", merged.Certification, merged.Certifications, merged.Cast)
	}
}
