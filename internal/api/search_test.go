// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One search answer for every client, scoped to the caller's libraries, with the car's wider track match

package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/google/uuid"
)

func (f *carFixture) search(t *testing.T, query, token string, kids bool) searchResponse {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/search?"+query, "", token, kids)
	if recorder.Code != http.StatusOK {
		t.Fatalf("search %q answered %d: %s", query, recorder.Code, recorder.Body.String())
	}
	var body searchResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode search answer: %v", err)
	}
	return body
}

func (f *carFixture) seedTitle(t *testing.T, libraryID uuid.UUID, mediaType, title string) uuid.UUID {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, mediaType)
	f.exec(`UPDATE media SET title = $2 WHERE id = $1`, mediaID, title)
	return mediaID
}

func (b searchResponse) names() (titles, artists, tracks, people []string) {
	for _, m := range b.Media {
		titles = append(titles, m.Title)
	}
	for _, a := range b.Artists {
		artists = append(artists, a.Name)
	}
	for _, tr := range b.Tracks {
		tracks = append(tracks, tr.TrackTitle)
	}
	for _, p := range b.People {
		people = append(people, p.Name)
	}
	return
}

func TestOneSearchAnswersEveryGroupFromTheCallersLibrariesOnly(t *testing.T) {
	f := newCarFixture(t)
	granted := f.seedAudioLibrary(t, true, false)
	f.seedAlbumByArtist(t, granted, "Nachtschicht", "Nachtmusik")
	f.seedPerson(t, f.seedTitle(t, granted, "movie", "Die Nacht"), "Nachtigall Darsteller", 101)
	hidden := f.seedAudioLibrary(t, false, false)
	f.seedAlbumByArtist(t, hidden, "Nachtfalke", "Nachtflug")
	f.seedPerson(t, f.seedTitle(t, hidden, "movie", "Nacht verborgen"), "Nachtwache Verborgen", 102)

	titles, artists, tracks, people := f.search(t, "q=nacht", f.viewerToken, false).names()
	slices.Sort(titles)
	if !slices.Equal(titles, []string{"Die Nacht", "Nachtmusik"}) {
		t.Errorf("titles = %v, want only the granted film and album", titles)
	}
	if !slices.Equal(artists, []string{"Nachtschicht"}) || !slices.Equal(tracks, []string{"Nachtmusik opener"}) {
		t.Errorf("artists = %v, tracks = %v, want only the granted ones", artists, tracks)
	}
	if !slices.Equal(people, []string{"Nachtigall Darsteller"}) {
		t.Errorf("people = %v, want only the cast of a granted title", people)
	}

	if titles, artists, tracks, people := f.search(t, "q=nacht", f.adminToken, false).names(); len(titles) != 4 || len(artists) != 2 || len(tracks) != 2 || len(people) != 2 {
		t.Fatalf("the admin found %v %v %v %v, want both libraries", titles, artists, tracks, people)
	}
	if titles, artists, tracks, people := f.search(t, "q=nacht", f.adminToken, true).names(); len(titles)+len(artists)+len(tracks)+len(people) != 0 {
		t.Errorf("kids mode without a kids library found %v %v %v %v", titles, artists, tracks, people)
	}

	recorder := f.do(t, http.MethodGet, "/api/media?q=zzz&library_id="+granted.String(), "", f.viewerToken, false)
	var listing MediaListResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil || listing.Total != 2 {
		t.Errorf("the library listing filtered on q, total = %d: %s", listing.Total, recorder.Body.String())
	}
}

func TestSearchRanksTitlesThatStartWithTheTermFirst(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedLibrary(t, true)
	f.seedTitle(t, library, "movie", "Rotkehlchen")
	f.seedTitle(t, library, "movie", "Abendrot")

	titles, _, _, _ := f.search(t, "q=rot", f.viewerToken, false).names()
	if !slices.Equal(titles, []string{"Rotkehlchen", "Abendrot"}) {
		t.Errorf("titles = %v, want the title starting with the term first", titles)
	}
}

func TestSearchTypesKeepOnlyThoseTitles(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	f.seedAlbumByArtist(t, library, "Sturm Band", "Sturmflut")
	f.seedPerson(t, f.seedTitle(t, library, "movie", "Sturmhoehe"), "Sturm Darsteller", 103)

	titles, artists, tracks, people := f.search(t, "q=sturm&types=movie,tv_series", f.viewerToken, false).names()
	if !slices.Equal(titles, []string{"Sturmhoehe"}) || len(artists)+len(tracks)+len(people) != 0 {
		t.Errorf("types=movie found %v %v %v %v, want the film alone", titles, artists, tracks, people)
	}
	if titles, _, _, _ := f.search(t, "q=sturm&types=bogus", f.viewerToken, false).names(); len(titles) != 0 {
		t.Errorf("an unknown type found %v, want nothing", titles)
	}
	if recorder := f.do(t, http.MethodGet, "/api/search?q=%20", "", f.viewerToken, false); recorder.Code != http.StatusBadRequest {
		t.Errorf("a blank query answered %d, want 400", recorder.Code)
	}
}

func TestTheCarFindsTracksByAlbumAndChaptersWhereTheAppDoesNot(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	album, albumTracks := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Angel"}})
	f.exec(`UPDATE media SET title = 'Mezzanine' WHERE id = $1`, album)
	_, chapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Kapitel Eins"}})

	carTrackIDs := func(term string) []string {
		recorder := f.do(t, http.MethodGet, "/api/car/browse?parent=search&q="+url.QueryEscape(term), "", f.viewerToken, false)
		var body struct {
			Items []carBrowseItem `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("car search %q answered %d: %s", term, recorder.Code, recorder.Body.String())
		}
		var ids []string
		for _, item := range body.Items {
			if item.Playable {
				ids = append(ids, item.ID[strings.LastIndex(item.ID, "/")+1:])
			}
		}
		return ids
	}
	appTrackIDs := func(term string) []string {
		var ids []string
		for _, track := range f.search(t, "q="+url.QueryEscape(term), f.viewerToken, false).Tracks {
			ids = append(ids, track.MediaFileID)
		}
		return ids
	}

	for _, tc := range []struct {
		term string
		car  []string
		app  []string
	}{
		{"angel", []string{albumTracks[0].String()}, []string{albumTracks[0].String()}},
		{"mezzanine", []string{albumTracks[0].String()}, nil},
		{"kapitel", []string{chapters[0].String()}, nil},
	} {
		if got := carTrackIDs(tc.term); !slices.Equal(got, tc.car) {
			t.Errorf("car search %q found tracks %v, want %v", tc.term, got, tc.car)
		}
		if got := appTrackIDs(tc.term); !slices.Equal(got, tc.app) {
			t.Errorf("app search %q found tracks %v, want %v", tc.term, got, tc.app)
		}
	}
}

func TestSearchSpellingAcrossGroups(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	film := f.seedTitle(t, library, "movie", "Target")
	album, files := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Target"}})
	person := f.seedPerson(t, film, "Target", 30001)
	cases := []struct {
		name, stored, query string
		want                bool
	}{
		{"sharp-s to ss", "Die gro\u00dfe Stra\u00dfe", "grosse strasse", true},
		{"ss to sharp-s", "Die grosse Strasse", "gro\u00dfe stra\u00dfe", true},
		{"capital sharp-s to ss", "GRO\u1e9eE STRA\u1e9eE", "grosse strasse", true},
		{"sharp-s case folding", "Die gro\u00dfe Stra\u00dfe", "GRO\u1e9eE STRA\u1e9eE", true},
		{"umlaut to base", "Die \u00c4rzte", "arzte", true},
		{"umlaut to digraph", "Die \u00c4rzte", "aerzte", true},
		{"digraph to umlaut", "Die Aerzte", "\u00e4rzte", true},
		{"base to umlaut", "Die Arzte", "\u00e4rzte", true},
		{"umlaut to digraph ue", "\u00dcberl\u00e4ufer", "ueberlaeufer", true},
		{"umlaut case control", "\u00dcberl\u00e4ufer", "\u00dcBERL\u00c4UFER", true},
		{"accent to base", "Am\u00e9lie", "amelie", true},
		{"base to accent", "Amelie", "am\u00e9lie", true},
		{"composed to decomposed", "Am\u00e9lie", "Ame\u0301lie", true},
		{"decomposed to composed", "Ame\u0301lie", "Am\u00e9lie", true},
		{"ligature oe", "\u0152uvre", "oeuvre", true},
		{"ligature ae", "\u00c6on", "aeon", true},
		{"slashed o", "S\u00f8ren", "soren", true},
		{"stroke l", "\u0141ukasz", "lukasz", true},
		{"curly apostrophe", "Schindler\u2019s Liste", "Schindler's Liste", true},
		{"apostrophe omitted", "Schindler's Liste", "Schindlers Liste", true},
		{"typographic hyphen", "Spider\u2013Man", "spider-man", true},
		{"nonbreaking hyphen", "Spider\u2011Man", "spider-man", true},
		{"hyphen as word separator", "Spider-Man", "spider man", true},
		{"double internal space", "The  Matrix", "the matrix", true},
		{"nonbreaking space", "The\u00a0Matrix", "the matrix", true},
		{"outside whitespace control", "The Matrix", "  The Matrix  ", true},
		{"word order", "Red Blue", "blue red", true},
		{"noncontiguous words", "The Lord of the Rings", "lord rings", true},
		{"literal percent", "Ordinary Target", "%", false},
		{"literal underscore", "Ordinary Target", "_", false},
		{"literal percent embedded", "AxxB", "A%B", false},
		{"literal underscore embedded", "AxxB", "A__B", false},
		{"percent exact", "100% Pure", "100%", true},
		{"underscore exact", "Under_score", "under_score", true},
	}
	for _, tc := range cases {
		f.exec(`UPDATE media SET title=$2, album_artist=$2 WHERE id IN ($1,$3)`, film, tc.stored, album)
		f.exec(`UPDATE media_files SET title=$2, artist=$2 WHERE id=$1`, files[0], tc.stored)
		f.exec(`UPDATE people SET name=$2 WHERE id=$1`, person, tc.stored)
		result := f.search(t, "q="+url.QueryEscape(tc.query), f.viewerToken, false)
		found := []bool{len(result.Media) > 0, len(result.Artists) > 0, len(result.Tracks) > 0, len(result.People) > 0}
		for group, got := range found {
			if got != tc.want {
				t.Errorf("%s group=%d got=%t want=%t", tc.name, group, got, tc.want)
			}
		}
	}
}

func TestSearchExplicitGroupsFindPlaylistTracks(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	album, tracks := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Needle Song"}})
	f.exec(`UPDATE media SET title = 'Needle Album' WHERE id = $1`, album)
	f.seedTitle(t, library, "movie", "Needle Film")
	result := f.search(t, "q=needle&groups=media,tracks&types=music", f.viewerToken, false)
	if len(result.Media) != 1 || result.Media[0].ID != album || len(result.Tracks) != 1 || result.Tracks[0].MediaFileID != tracks[0].String() {
		t.Fatalf("playlist results = %+v", result)
	}
	if len(result.Artists)+len(result.People) != 0 {
		t.Fatal("unrequested result groups were queried")
	}
	result = f.search(t, "q=needle&groups=tracks&limit=invalid", f.viewerToken, false)
	if len(result.Media) != 0 || len(result.Tracks) != 1 {
		t.Fatalf("track-only results = %+v", result)
	}
	response := f.do(t, http.MethodGet, "/api/search?q=needle&groups=invalid", "", f.viewerToken, false)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unknown group answered %d", response.Code)
	}
}

func TestSearchReportsEachGroupsLimit(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	film := f.seedTitle(t, library, "movie", "Limit Film")
	for i := range 21 {
		name := "Limit " + uuid.NewString()
		f.seedAlbumByArtist(t, library, name, name)
		if i < 13 {
			f.seedPerson(t, film, name, int64(31000+i))
		}
	}
	result := f.search(t, "q=limit", f.viewerToken, false)
	if len(result.Media) != result.Limits.Media || len(result.Artists) != result.Limits.Artists || len(result.Tracks) != result.Limits.Tracks || len(result.People) != result.Limits.People {
		t.Fatalf("result lengths do not match announced limits: %+v", result.Limits)
	}
	if !result.HasMore.Media || !result.HasMore.Artists || !result.HasMore.Tracks || !result.HasMore.People {
		t.Fatalf("truncation is missing: %+v", result.HasMore)
	}
	result = f.search(t, "q=limit&groups=media&limit=100", f.viewerToken, false)
	if len(result.Media) != 22 || result.HasMore.Media || result.Limits.Media != 100 {
		t.Fatalf("complete result is marked truncated: %+v", result)
	}
}

func (b searchResponse) episodeTitles() []string {
	titles := []string{}
	for _, hit := range b.Episodes {
		titles = append(titles, hit.EpisodeTitle)
	}
	return titles
}

func (f *carFixture) seedEpisode(t *testing.T, library uuid.UUID, title, aired string) uuid.UUID {
	t.Helper()
	file, _ := f.seedEpisodes(t, library)
	f.exec(`UPDATE tv_episodes SET title = $2, air_date = $3 WHERE media_file_id = $1`, file, title, aired)
	f.exec(`UPDATE media_files SET duration_seconds = 1000 WHERE id = $1`, file)
	return file
}

func TestSearchFindsEpisodesByTheirTitle(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedLibrary(t, true)
	older := f.seedEpisode(t, library, "Der Krater am S\u00fcdpol", "2023-04-01")
	f.seedEpisode(t, library, "Neues vom Krater", "2024-01-01")
	f.seedEpisode(t, library, "Ein Krater im Eis", "2025-01-01")
	f.seedEpisode(t, f.seedLibrary(t, false), "Krater ohne Freigabe", "2025-06-01")
	gone := f.seedEpisode(t, library, "Krater ohne Datei", "2025-06-01")
	f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, gone)
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched) VALUES ($1, $2, 250, FALSE)`, f.viewer, older)

	if got := f.search(t, "q=krater", f.viewerToken, false).episodeTitles(); !slices.Equal(got, []string{"Ein Krater im Eis", "Neues vom Krater", "Der Krater am S\u00fcdpol"}) {
		t.Errorf("episodes = %v, want the playable ones of the granted library, the newest first", got)
	}
	found := f.search(t, "q=suedpol+krater&groups=episodes", f.viewerToken, false)
	if len(found.Episodes) != 1 || len(found.Media) != 0 {
		t.Fatalf("two words found %+v", found)
	}
	hit := found.Episodes[0]
	if hit.MediaFileID != older || hit.Title != "Authz Title" || hit.MediaType != "tv_series" || hit.SeasonNumber != 1 || hit.CurrentTimeSeconds != 250 || hit.ProgressPercent != 25 || hit.Watched {
		t.Errorf("the entry does not play like one of Continue watching: %+v", hit)
	}
	if got := f.search(t, "q=krater&types=tv_series", f.viewerToken, false); len(got.Episodes) != 0 {
		t.Errorf("types alone answers titles, got %v", got.episodeTitles())
	}
	if got := f.search(t, "q=krater", f.viewerToken, true); len(got.Episodes) != 0 {
		t.Errorf("kids mode without a grant sees %v", got.episodeTitles())
	}
}

func TestSearchFollowsARenamedAndADeletedEpisode(t *testing.T) {
	f := newCarFixture(t)
	file := f.seedEpisode(t, f.seedLibrary(t, true), "Vorher", "2024-01-01")
	f.exec(`UPDATE tv_episodes SET title = 'Nachher' WHERE media_file_id = $1`, file)
	if got := f.search(t, "q=vorher", f.viewerToken, false).episodeTitles(); len(got) != 0 {
		t.Errorf("the old title still finds %v", got)
	}
	if got := f.search(t, "q=nachher", f.viewerToken, false).episodeTitles(); len(got) != 1 {
		t.Errorf("the new title finds %v", got)
	}
	f.exec(`DELETE FROM tv_episodes WHERE media_file_id = $1`, file)
	if got := f.search(t, "q=nachher", f.viewerToken, false).episodeTitles(); len(got) != 0 {
		t.Errorf("a deleted episode is found, %v", got)
	}
}

func TestSquareCoversAreAnnouncedWhereverATitleIsListed(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedLibrary(t, true)
	file := f.seedEpisode(t, library, "Quadrat", "2024-01-01")
	var mediaID uuid.UUID
	if err := f.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, file).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media SET title = 'Quadrat' WHERE id = $1`, mediaID)
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at) VALUES ($1, $2, 250, FALSE, NOW())`, f.viewer, file)
	list := uuid.New()
	f.exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'Liste')`, list, f.viewer)
	f.exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, 1)`, list, mediaID)
	for _, square := range []bool{true, false} {
		f.exec(`UPDATE libraries SET square_posters = $2 WHERE id = $1`, library, square)
		for _, path := range []string{"/api/media?library_id=" + library.String(), "/api/tv?library_id=" + library.String(), "/api/tv/" + mediaID.String(), "/api/media/" + mediaID.String(),
			"/api/search?q=quadrat", "/api/playback/recent", "/api/lists/" + list.String(), "/api/libraries/" + library.String() + "/recent"} {
			response := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
			if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"square_poster":true`) != square {
				t.Errorf("square=%v, %s answered %d: %.200s", square, path, response.Code, response.Body.String())
			}
		}
		if body := f.do(t, http.MethodGet, "/api/libraries", "", f.viewerToken, false).Body.String(); strings.Contains(body, `"square_posters":true`) != square {
			t.Errorf("square=%v, the library list says %.300s", square, body)
		}
	}
}

func TestSearchDoesNotHideFailedGroups(t *testing.T) {
	for _, table := range []string{"media_files_search", "tv_episodes_search", "people"} {
		t.Run(table, func(t *testing.T) {
			f := newCarFixture(t)
			if table != "people" && database.SQLDialect().Name() != string(database.BackendSQLite) {
				t.Skip("the trigram tables are SQLite-only")
			}
			f.exec(`ALTER TABLE ` + table + ` RENAME TO unavailable_search_group`)
			t.Cleanup(func() { f.exec(`ALTER TABLE unavailable_search_group RENAME TO ` + table) })
			response := f.do(t, http.MethodGet, "/api/search?q=needle", "", f.viewerToken, false)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("a failed search group answered %d: %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestSearchExactSpellingAndPhraseRanksBeforeAliasesAndWords(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedLibrary(t, true)
	for _, title := range []string{"\u00c4rzte", "Die Arzte", "Arzte", "Arzte Live", "Aerzte Live"} {
		f.seedTitle(t, library, "movie", title)
	}
	titles, _, _, _ := f.search(t, "q=arzte", f.viewerToken, false).names()
	if len(titles) != 5 || !slices.Equal(titles[:3], []string{"Arzte", "Arzte Live", "Die Arzte"}) {
		t.Fatalf("spelling ranking = %v", titles)
	}
	for _, title := range []string{"Red and Blue", "Blue Red", "The Red Blue Film", "Red Blue"} {
		f.seedTitle(t, library, "movie", title)
	}
	titles, _, _, _ = f.search(t, "q=red+blue", f.viewerToken, false).names()
	if len(titles) != 4 || !slices.Equal(titles[:2], []string{"Red Blue", "The Red Blue Film"}) {
		t.Fatalf("phrase ranking = %v", titles)
	}
	titles, _, _, _ = f.search(t, "q=red+missing", f.viewerToken, false).names()
	if len(titles) != 0 {
		t.Fatalf("a missing search word was ignored: %v", titles)
	}
}

func TestCarBrowseAndVoiceShareSearchSpellingAndWords(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	album, files := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Gr\u00f6\u00dfe der Stra\u00dfe"}})
	f.exec(`UPDATE media SET title = 'Live Album', album_artist = 'The Band' WHERE id = $1`, album)
	for _, path := range []string{"/api/car/browse?parent=search&q=", "/api/car/resolve?id=search&q="} {
		for _, term := range []string{"groesse strasse", "strasse live", "band strasse"} {
			response := f.do(t, http.MethodGet, path+url.QueryEscape(term), "", f.viewerToken, false)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), files[0].String()) {
				t.Errorf("%s %q answered %d: %s", path, term, response.Code, response.Body.String())
			}
		}
	}
}

func TestSearchVariantsKeepGrantsKidsAndMissingTrackFilters(t *testing.T) {
	f := newCarFixture(t)
	visible := f.seedAudioLibrary(t, true, true)
	hidden := f.seedAudioLibrary(t, false, false)
	for index, library := range []uuid.UUID{visible, hidden} {
		album, _ := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Die \u00c4rzte"}})
		f.exec(`UPDATE media SET title=$2, album_artist=$2 WHERE id=$1`, album, "Die \u00c4rzte")
		f.seedPerson(t, album, "Die \u00c4rzte", int64(42000+index))
	}
	for _, kids := range []bool{false, true} {
		result := f.search(t, "q=aerzte", f.viewerToken, kids)
		if len(result.Media) != 1 || len(result.Artists) != 1 || len(result.Tracks) != 1 || len(result.People) != 1 {
			t.Fatalf("kids=%t grants escaped: %+v", kids, result)
		}
		f.exec(`UPDATE media_files SET missing_since=NOW() WHERE media_id=$1`, result.Media[0].ID)
		result = f.search(t, "q=aerzte", f.viewerToken, kids)
		if len(result.Tracks) != 0 {
			t.Fatalf("kids=%t returned missing tracks: %+v", kids, result.Tracks)
		}
		f.exec(`UPDATE media_files SET missing_since=NULL WHERE media_id=$1`, result.Media[0].ID)
	}
}

func TestSearchForgivesTyposAndAbbreviationsAfterTheLiteralMatch(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	film := f.seedTitle(t, library, "movie", "Placeholder")
	album, files := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Placeholder"}})
	person := f.seedPerson(t, film, "Placeholder", 30101)
	hidden := f.seedTitle(t, f.seedLibrary(t, false), "movie", "Placeholder")
	hiddenPerson := f.seedPerson(t, hidden, "Placeholder", 30102)
	cases := []struct {
		name, group, query, stored string
		want                       bool
		besideGroup, beside        string
	}{
		{"one missing letter", "media", "johny english", "Johnny English", true, "", ""},
		{"a typo and the start of the last word", "media", "johny eng", "Johnny English Reborn", true, "", ""},
		{"dr for doctor", "media", "dr. who", "Doctor Who", true, "", ""},
		{"doctor for dr", "media", "doctor strange", "Dr. Strange", true, "", ""},
		{"mister for mr", "media", "mister bean", "Mr. Bean", true, "", ""},
		{"saint for st", "media", "saint elmos fire", "St. Elmo's Fire", true, "", ""},
		{"versus for vs", "media", "kramer versus kramer", "Kramer vs. Kramer", true, "", ""},
		{"volume for vol", "media", "kill bill volume 1", "Kill Bill: Vol. 1", true, "", ""},
		{"pt and a digit for part and a roman numeral", "media", "back to the future pt 2", "Back to the Future Part II", true, "", ""},
		{"and for the ampersand", "media", "rock and roll circus", "Rock & Roll Circus", true, "", ""},
		{"a digit for a roman numeral", "media", "rocky 5", "Rocky V", true, "", ""},
		{"one word for a hyphenated pair", "media", "spiderman", "Spider-Man", true, "", ""},
		{"two edits in a long name", "people", "tchaikovsky", "Tschaikowsky", true, "", ""},
		{"a typo in an artist", "artists", "massive atack", "Massive Attack", true, "", ""},
		{"tracks stay literal", "tracks", "mezanine", "Mezzanine", false, "", ""},
		{"four letters stay literal", "media", "last", "Fast", false, "", ""},
		{"three letters stay literal", "media", "abd", "Abc", false, "", ""},
		{"three letters with an abbreviation stay literal", "media", "dr x", "Doctor X", false, "", ""},
		{"different numerals stay apart", "media", "rocky 3", "Rocky II", false, "", ""},
		{"years stay literal", "media", "2013", "2012", false, "", ""},
		{"a leading v is no numeral", "media", "5 for vendetta", "V for Vendetta", false, "", ""},
		{"the first letter stays", "people", "kristina", "Christina", false, "", ""},
		{"too many short typos", "media", "hary poter filosofer", "Harry Potter and the Philosopher's Stone", false, "", ""},
		{"a word some title carries whole stays literal", "people", "alien", "Woody Allen", false, "media", "Alien"},
		{"a word some person carries whole stays literal", "media", "alien", "Allen", false, "people", "Alien"},
		{"a word some album artist carries whole stays literal", "media", "alien", "Allen", false, "artists", "Alien"},
		{"a word only a hidden title carries whole still forgives", "media", "alien", "Allen", true, "hidden", "Alien"},
		{"a word only a hidden person carries whole still forgives", "media", "alien", "Allen", true, "hiddenPeople", "Alien"},
	}
	for _, tc := range cases {
		slots := map[string]string{"media": "", "artists": "", "tracks": "", "people": "", "hidden": "", "hiddenPeople": ""}
		slots[tc.group] = tc.stored
		if tc.besideGroup != "" {
			slots[tc.besideGroup] = tc.beside
		}
		for group, value := range slots {
			if value == "" {
				slots[group] = "Placeholder"
			}
		}
		f.exec(`UPDATE media SET title=$2 WHERE id=$1`, film, slots["media"])
		f.exec(`UPDATE media SET title=$2 WHERE id=$1`, hidden, slots["hidden"])
		f.exec(`UPDATE media SET album_artist=$2 WHERE id=$1`, album, slots["artists"])
		f.exec(`UPDATE media_files SET title=$2 WHERE id=$1`, files[0], slots["tracks"])
		f.exec(`UPDATE people SET name=$2 WHERE id=$1`, person, slots["people"])
		f.exec(`UPDATE people SET name=$2 WHERE id=$1`, hiddenPerson, slots["hiddenPeople"])
		titles, artists, tracks, people := f.search(t, "q="+url.QueryEscape(tc.query), f.viewerToken, false).names()
		found := map[string][]string{"media": titles, "artists": artists, "tracks": tracks, "people": people}[tc.group]
		if got := slices.Contains(found, tc.stored); got != tc.want {
			t.Errorf("%s: %q found %s %v, want %q found=%t", tc.name, tc.query, tc.group, found, tc.stored, tc.want)
		}
	}
}

func TestForgivingSearchKeepsGrantsAndKidsMode(t *testing.T) {
	f := newCarFixture(t)
	f.seedTitle(t, f.seedLibrary(t, false), "movie", "Johnny English")
	f.seedTitle(t, f.seedLibrary(t, true), "movie", "Johnny English Reborn")

	if titles, _, _, _ := f.search(t, "q=johny+english", f.viewerToken, false).names(); !slices.Equal(titles, []string{"Johnny English Reborn"}) {
		t.Errorf("the viewer found %v, want only the title from the granted library", titles)
	}
	if titles, _, _, _ := f.search(t, "q=johny+english", f.adminToken, false).names(); len(titles) != 2 {
		t.Errorf("the admin found %v, want both titles", titles)
	}
	if titles, _, _, _ := f.search(t, "q=johny+english", f.viewerToken, true).names(); len(titles) != 0 {
		t.Errorf("kids mode found %v, want nothing outside the kids libraries", titles)
	}
}

func TestForgivingMatchesFollowTheLiteralOnesBestFirst(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedLibrary(t, true)
	for i, title := range []string{"Jonny Englisch", "Johnny English Reborn", "Johny Englisch", "Johnny English", "Johny English Fan Club"} {
		f.seedPerson(t, f.seedTitle(t, library, "movie", title), title, int64(30110+i))
	}
	titles, _, _, people := f.search(t, "q=johny+english", f.viewerToken, false).names()
	want := []string{"Johny English Fan Club", "Johnny English", "Johny Englisch", "Johnny English Reborn", "Jonny Englisch"}
	if !slices.Equal(titles, want) {
		t.Errorf("titles = %v, want the literal hit, then by edits, leftover words and name", titles)
	}
	if !slices.Equal(people, want) {
		t.Errorf("people = %v, want the literal hit, then by edits, leftover words and name", people)
	}
	result := f.search(t, "q=johny+english&limit=1", f.viewerToken, false)
	if titles, _, _, _ := result.names(); !slices.Equal(titles, want[:1]) || !result.HasMore.Media {
		t.Errorf("limit=1 answered %v has_more=%t, want the literal hit and more to come", titles, result.HasMore.Media)
	}
}

func TestForgivingSearchKeepsItsCandidatesPerAccountForAMinute(t *testing.T) {
	f := newCarFixture(t)
	f.server.searchCandidates.ttl = time.Minute
	granted := f.seedLibrary(t, true)
	f.seedTitle(t, granted, "movie", "Johnny English")
	f.seedTitle(t, f.seedLibrary(t, false), "movie", "Johnny English Reborn")
	found := func(token string, kids bool) []string {
		titles, _, _, _ := f.search(t, "q=johny+english", token, kids).names()
		return titles
	}

	if titles := found(f.viewerToken, false); !slices.Equal(titles, []string{"Johnny English"}) {
		t.Fatalf("the viewer found %v, want the title from the granted library", titles)
	}
	if titles := found(f.adminToken, false); len(titles) != 2 {
		t.Errorf("the admin found %v after the viewer searched, want both titles from a list of its own", titles)
	}
	if titles := found(f.viewerToken, true); len(titles) != 0 {
		t.Errorf("kids mode found %v after the same account searched, want nothing", titles)
	}

	f.seedTitle(t, granted, "movie", "Johnny English Strikes Again")
	if titles := found(f.viewerToken, false); !slices.Equal(titles, []string{"Johnny English"}) {
		t.Errorf("the viewer found %v within the minute, want the kept list", titles)
	}
	f.server.searchCandidates.ttl = time.Nanosecond
	if titles := found(f.viewerToken, false); len(titles) != 2 {
		t.Errorf("the viewer found %v once the list expired, want the new title as well", titles)
	}
}

func TestAKeptCandidateListShowsNothingAfterItsGrantIsRevoked(t *testing.T) {
	f := newCarFixture(t)
	f.server.searchCandidates.ttl = time.Minute
	library := f.seedLibrary(t, true)
	f.seedTitle(t, library, "movie", "Johnny English")
	found := func() []string {
		titles, _, _, _ := f.search(t, "q=johny+english", f.viewerToken, false).names()
		return titles
	}
	if titles := found(); !slices.Equal(titles, []string{"Johnny English"}) {
		t.Fatalf("the viewer found %v before the grant was revoked", titles)
	}
	f.exec(`DELETE FROM library_permissions WHERE library_id = $1 AND user_id = $2`, library, f.viewer)
	if titles := found(); len(titles) != 0 {
		t.Errorf("the viewer found %v within the minute after the grant was revoked, want nothing", titles)
	}
	f.server.searchCandidates.mu.Lock()
	kept := len(f.server.searchCandidates.entries)
	f.server.searchCandidates.mu.Unlock()
	if kept == 0 {
		t.Error("no list was kept, so the search did not answer from one")
	}
	f.server.searchCandidates.ttl = time.Nanosecond
	f.server.searchCandidates.get("the key of another search")
	f.server.searchCandidates.mu.Lock()
	kept = len(f.server.searchCandidates.entries)
	f.server.searchCandidates.mu.Unlock()
	if kept != 0 {
		t.Errorf("%d lists stayed in memory after they ran out, want the next read to drop them", kept)
	}
}
