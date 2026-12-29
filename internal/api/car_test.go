// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the car browse and resolve endpoints, their queue order, their access rules and where an audiobook picks up

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Browsing goes through the kids device while kids is set
type carFixture struct {
	*authzFixture
	kids bool
}

func newCarFixture(t *testing.T) *carFixture {
	t.Helper()
	return &carFixture{authzFixture: newAuthzFixture(t)}
}

type carTrack struct {
	disc  int
	track int
	title string
}

func (f *carFixture) seedAudioLibrary(t *testing.T, granted, kidsAllowed bool) uuid.UUID {
	t.Helper()
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'car-scratch', 'music')`, libraryID)
	if granted {
		f.exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, f.viewer)
	}
	if kidsAllowed {
		f.exec(`INSERT INTO kids_library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, f.viewer)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	return libraryID
}

func (f *carFixture) seedAlbum(t *testing.T, libraryID uuid.UUID, mediaType string, tracks []carTrack) (uuid.UUID, []uuid.UUID) {
	t.Helper()
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type, album_artist) VALUES ($1, $2, 'Car Album', $3, 'Car Artist')`,
		mediaID, libraryID, mediaType)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })

	fileIDs := make([]uuid.UUID, 0, len(tracks))
	for _, track := range tracks {
		fileID := uuid.New()
		f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, disc_number, track_number, duration_seconds)
		        VALUES ($1, $2, $3, $4, 'Car Artist', $5, $6, 600)`,
			fileID, mediaID, fmt.Sprintf("audio/%s.mp3", fileID), track.title, track.disc, track.track)
		fileIDs = append(fileIDs, fileID)
	}
	return mediaID, fileIDs
}

func (f *carFixture) seedPlaylist(t *testing.T, shared bool, fileIDs ...uuid.UUID) uuid.UUID {
	t.Helper()
	playlistID := uuid.New()
	f.exec(`INSERT INTO playlists (id, owner_id, name) VALUES ($1, $2, 'Car Playlist')`, playlistID, f.admin)
	for position, fileID := range fileIDs {
		f.exec(`INSERT INTO playlist_tracks (playlist_id, media_file_id, position) VALUES ($1, $2, $3)`,
			playlistID, fileID, position)
	}
	if shared {
		f.exec(`INSERT INTO playlist_shares (playlist_id, user_id) VALUES ($1, $2)`, playlistID, f.viewer)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM playlists WHERE id = $1`, playlistID) })
	return playlistID
}

func (f *carFixture) resolve(t *testing.T, id string, kids bool) carResolveResponse {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/car/resolve?id="+id, "", f.viewerToken, kids)
	if recorder.Code != http.StatusOK {
		t.Fatalf("resolving %q answered %d: %s", id, recorder.Code, recorder.Body.String())
	}
	var res carResolveResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode resolve answer: %v: %s", err, recorder.Body.String())
	}
	return res
}

func trackTitles(tracks []MusicTrackResponse) []string {
	titles := make([]string, 0, len(tracks))
	for _, track := range tracks {
		titles = append(titles, track.TrackTitle)
	}
	return titles
}

func TestCarResolveQueuesAnAlbumInPlayOrder(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	album, files := f.seedAlbum(t, library, "music", []carTrack{
		{2, 1, "Second disc opener"},
		{1, 2, "Closer"},
		{1, 1, "Opener"},
	})

	res := f.resolve(t, "album/"+album.String()+"/"+files[1].String(), false)
	want := []string{"Opener", "Closer", "Second disc opener"}
	if got := trackTitles(res.Tracks); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the queue came back as %v, want %v", got, want)
	}
	if res.StartIndex != 1 {
		t.Errorf("the queue starts at %d, want the requested file at 1", res.StartIndex)
	}
	if res.StartTimeSeconds != 0 {
		t.Errorf("a music album resumed at %v seconds, want 0", res.StartTimeSeconds)
	}
	if res.MediaType != "music" {
		t.Errorf("the queue reports media type %q, want music", res.MediaType)
	}
}

func TestCarResolveHidesWhatTheCallerMayNotSee(t *testing.T) {
	cases := []struct {
		name string
		kids bool
		id   func(*carFixture, *testing.T) string
	}{
		{
			name: "an album in a library the user was never granted",
			id: func(f *carFixture, t *testing.T) string {
				album, _ := f.seedAlbum(t, f.seedAudioLibrary(t, false, true), "music", []carTrack{{1, 1, "Ungranted"}})
				return "album/" + album.String()
			},
		},
		{
			name: "an album whose library is outside the kids allow-list",
			kids: true,
			id: func(f *carFixture, t *testing.T) string {
				album, _ := f.seedAlbum(t, f.seedAudioLibrary(t, true, false), "music", []carTrack{{1, 1, "Grown-up"}})
				return "album/" + album.String()
			},
		},
		{
			name: "a playlist the user neither owns nor is shared with",
			id: func(f *carFixture, t *testing.T) string {
				_, files := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "music", []carTrack{{1, 1, "Private"}})
				return "playlist/" + f.seedPlaylist(t, false, files[0]).String()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" resolves empty", func(t *testing.T) {
			f := newCarFixture(t)
			res := f.resolve(t, tc.id(f, t), tc.kids)
			if len(res.Tracks) != 0 {
				t.Errorf("the queue carries %v, want nothing", trackTitles(res.Tracks))
			}
		})
	}
}

// Guards the case above against passing on an unrelated failure
func TestCarResolveKeepsAnAllowedAlbumInKidsMode(t *testing.T) {
	f := newCarFixture(t)
	album, _ := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "music", []carTrack{{1, 1, "Allowed"}})

	res := f.resolve(t, "album/"+album.String(), true)
	if got := trackTitles(res.Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"Allowed"}) {
		t.Errorf("the queue came back as %v, want the allowed track", got)
	}
}

func TestCarResolveSharedPlaylistDropsTracksFromUngrantedLibraries(t *testing.T) {
	f := newCarFixture(t)
	_, granted := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "music", []carTrack{{1, 1, "Granted track"}})
	_, hidden := f.seedAlbum(t, f.seedAudioLibrary(t, false, false), "music", []carTrack{{1, 1, "Hidden track"}})
	playlist := f.seedPlaylist(t, true, granted[0], hidden[0])

	res := f.resolve(t, "playlist/"+playlist.String(), false)
	if got := trackTitles(res.Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"Granted track"}) {
		t.Errorf("a shared playlist resolved to %v, want only the granted track", got)
	}

	// The web endpoint shares the query, so it has to answer the same
	recorder := f.do(t, http.MethodGet, "/api/playlists/"+playlist.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("reading the shared playlist answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Tracks []MusicTrackResponse `json:"tracks"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode playlist answer: %v", err)
	}
	if got := trackTitles(body.Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"Granted track"}) {
		t.Errorf("the playlist endpoint answered %v, want only the granted track", got)
	}
}

func TestCarResolveResumesAnAudiobook(t *testing.T) {
	cases := []struct {
		name      string
		watched   []bool
		positions []float64
		wantIndex int
		wantTime  float64
	}{
		{"an untouched book starts at the first chapter", []bool{false, false, false}, []float64{0, 0, 0}, 0, 0},
		{"a book resumes inside the chapter it stopped in", []bool{true, false, false}, []float64{600, 42, 0}, 1, 42},
		{"a finished chapter in the middle does not win over an earlier unfinished one",
			[]bool{false, true, false}, []float64{17, 600, 0}, 0, 17},
		{"the last chapter resumes at its stored position", []bool{true, true, false}, []float64{600, 600, 90}, 2, 90},
		{"a fully finished book starts over", []bool{true, true, true}, []float64{600, 600, 600}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCarFixture(t)
			book, files := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "audiobook", []carTrack{
				{1, 1, "Chapter one"}, {1, 2, "Chapter two"}, {1, 3, "Chapter three"},
			})
			for i, fileID := range files {
				f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched)
				        VALUES ($1, $2, $3, $4)`, f.viewer, fileID, tc.positions[i], tc.watched[i])
			}

			res := f.resolve(t, "audiobook/"+book.String(), false)
			if res.MediaType != "audiobook" {
				t.Errorf("the queue reports media type %q, want audiobook", res.MediaType)
			}
			if res.StartIndex != tc.wantIndex || res.StartTimeSeconds != tc.wantTime {
				t.Errorf("the book resumed at index %d and %v seconds, want %d and %v",
					res.StartIndex, res.StartTimeSeconds, tc.wantIndex, tc.wantTime)
			}
		})
	}
}

func TestCarBrowseListsAnAudiobooksChapters(t *testing.T) {
	f := newCarFixture(t)
	book, files := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "audiobook", []carTrack{
		{1, 1, "Chapter one"}, {1, 2, "Chapter two"},
	})

	recorder := f.do(t, http.MethodGet, "/api/car/browse?parent=audiobook/"+book.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("browsing into the book answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Items []carBrowseItem `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode browse answer: %v", err)
	}
	if len(body.Items) != 2 {
		t.Fatalf("the book listed %d chapters, want 2: %s", len(body.Items), recorder.Body.String())
	}
	// The chapter ids have to resolve back as a book, not as a music album
	if want := "audiobook/" + book.String() + "/" + files[0].String(); body.Items[0].ID != want {
		t.Errorf("the first chapter is listed as %q, want %q", body.Items[0].ID, want)
	}
}

func TestCarResolveNamesUntaggedTracksAfterTheirFile(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Car Album', 'music')`, mediaID, library)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, track_number) VALUES ($1, $2, $3, '', 1)`,
		uuid.New(), mediaID, "audio/car-untagged/03 Wide_Open_Road.flac")

	res := f.resolve(t, "album/"+mediaID.String(), false)
	if got := trackTitles(res.Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"03 Wide Open Road"}) {
		t.Errorf("an untagged track came back as %v, want its file name", got)
	}
}

func TestCarResolveCapsTheQueue(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Car Long Album', 'music')`, mediaID, library)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })
	for g := 1; g <= carTrackLimit+10; g++ {
		f.exec(`INSERT INTO media_files (id, media_id, file_path, title, track_number) VALUES ($1, $2, $3, $4, $5)`,
			uuid.New(), mediaID, fmt.Sprintf("audio/car-long/%d-%s.mp3", g, mediaID.String()), fmt.Sprintf("Track %d", g), g)
	}

	res := f.resolve(t, "album/"+mediaID.String(), false)
	if len(res.Tracks) != carTrackLimit {
		t.Errorf("the queue carries %d tracks, want the cap of %d", len(res.Tracks), carTrackLimit)
	}
}

func TestCarResolveRefusesIdsTheBrowseTreeNeverEmits(t *testing.T) {
	f := newCarFixture(t)
	album, files := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "music", []carTrack{{1, 1, "Only"}})

	malformed := []string{
		"",
		"albums",
		"album",
		"album/not-a-uuid",
		"album/" + album.String() + "/" + files[0].String() + "/" + files[0].String(),
		"playlist/" + album.String() + "/nope",
		"favorites/nope",
	}
	for _, id := range malformed {
		t.Run("id "+id+" is refused", func(t *testing.T) {
			recorder := f.do(t, http.MethodGet, "/api/car/resolve?id="+id, "", f.viewerToken, false)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("answered %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
		})
	}
}

func (f *carFixture) browse(t *testing.T, parent string) []carBrowseItem {
	t.Helper()
	recorder := f.do(t, http.MethodGet, "/api/car/browse?parent="+url.QueryEscape(parent), "", f.viewerToken, f.kids)
	if recorder.Code != http.StatusOK {
		t.Fatalf("browsing %q answered %d: %s", parent, recorder.Code, recorder.Body.String())
	}
	var body struct {
		Items []carBrowseItem `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode browse answer: %v: %s", err, recorder.Body.String())
	}
	return body.Items
}

func (f *carFixture) seedAlbumByArtist(t *testing.T, libraryID uuid.UUID, artist, title string) uuid.UUID {
	t.Helper()
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type, album_artist) VALUES ($1, $2, $3, 'music', $4)`,
		mediaID, libraryID, title, artist)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })
	f.exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, track_number, duration_seconds)
	        VALUES ($1, $2, $3, $4, $5, 1, 600)`,
		uuid.New(), mediaID, fmt.Sprintf("audio/%s.mp3", mediaID), title+" opener", artist)
	return mediaID
}

func itemIDs(items []carBrowseItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func hasItemID(items []carBrowseItem, id string) bool {
	for _, item := range items {
		if item.ID == id {
			return true
		}
	}
	return false
}

func TestCarBrowseOffersArtistsFromTheRoot(t *testing.T) {
	f := newCarFixture(t)
	f.seedAlbumByArtist(t, f.seedAudioLibrary(t, true, true), "Portishead", "Dummy")

	if !hasItemID(f.browse(t, "root"), "artists") {
		t.Fatalf("the root has no artists node, it offers %v", itemIDs(f.browse(t, "root")))
	}
	if !hasItemID(f.browse(t, "artists"), "artist/Portishead") {
		t.Errorf("the artists node does not name Portishead, it lists %v", itemIDs(f.browse(t, "artists")))
	}
}

// The name is the id, so a slash in it must not be read as another segment
func TestCarBrowseArtistKeepsASlashInTheName(t *testing.T) {
	f := newCarFixture(t)
	album := f.seedAlbumByArtist(t, f.seedAudioLibrary(t, true, true), "AC/DC", "Back in Black")

	items := f.browse(t, "artist/AC/DC")
	if len(items) != 1 || items[0].ID != "album/"+album.String() {
		t.Fatalf("AC/DC browsed to %v, want the one album", itemIDs(items))
	}
	if items[0].Playable || !items[0].Browsable {
		t.Errorf("the album row is playable=%v browsable=%v, want browsable", items[0].Playable, items[0].Browsable)
	}
}

func TestCarBrowseArtistsHideUngrantedLibraries(t *testing.T) {
	f := newCarFixture(t)
	f.seedAlbumByArtist(t, f.seedAudioLibrary(t, true, true), "Granted Player", "For You")
	f.seedAlbumByArtist(t, f.seedAudioLibrary(t, false, false), "Hidden Player", "Not For You")

	artists := f.browse(t, "artists")
	if !hasItemID(artists, "artist/Granted Player") {
		t.Fatalf("a granted artist is missing, the node lists %v", itemIDs(artists))
	}
	if hasItemID(artists, "artist/Hidden Player") {
		t.Errorf("an artist from an ungranted library is listed: %v", itemIDs(artists))
	}
	if items := f.browse(t, "artist/Hidden Player"); len(items) != 0 {
		t.Errorf("an ungranted artist browsed to %v, want nothing", itemIDs(items))
	}
}

func TestCarBrowseSearchNamesArtistsAndTracks(t *testing.T) {
	f := newCarFixture(t)
	album := f.seedAlbumByArtist(t, f.seedAudioLibrary(t, true, true), "Massive Attack", "Mezzanine")

	items := f.browse(t, "search")
	if len(items) != 0 {
		t.Errorf("an empty query answered %v, want nothing", itemIDs(items))
	}

	recorder := f.do(t, http.MethodGet, "/api/car/browse?parent=search&q=massive", "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("searching answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Items []carBrowseItem `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode search answer: %v", err)
	}
	if !hasItemID(body.Items, "artist/Massive Attack") {
		t.Errorf("the search did not name the artist, it answered %v", itemIDs(body.Items))
	}
	// Track hits must carry an id the resolve endpoint accepts, so they point into their album
	track := ""
	for _, item := range body.Items {
		if item.Playable {
			track = item.ID
			break
		}
	}
	if !strings.HasPrefix(track, "album/"+album.String()+"/") {
		t.Errorf("the track hit is %q, want it to point into album %s", track, album)
	}
}

// The newest edit coming first made a long playlist list unsearchable while driving
func TestCarPlaylistsAreListedAlphabetically(t *testing.T) {
	f := newCarFixture(t)
	for i, name := range []string{"beach", "Drive", "Zebra", "autobahn"} {
		id := uuid.New()
		f.exec(`INSERT INTO playlists (id, owner_id, name, updated_at) VALUES ($1, $2, $3, $4)`,
			id, f.viewer, name, fmt.Sprintf("2026-10-0%d 12:00:00", i+1))
		t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM playlists WHERE id = $1`, id) })
	}
	var got []string
	for _, item := range f.browse(t, "playlists") {
		got = append(got, item.Title)
	}
	want := []string{"autobahn", "beach", "Drive", "Zebra"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("playlists came back as %v, want %v", got, want)
	}
}

// The car links the artist and album lines of a playing track, which needs the album artist and the year on every queued track
func TestCarQueuedTracksCarryAlbumArtistAndYear(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, false)
	album, _ := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Zeit"}})
	f.exec(`UPDATE media SET release_date = '2022-04-29' WHERE id = $1`, album)

	res := f.resolve(t, "album/"+album.String(), false)
	if len(res.Tracks) != 1 {
		t.Fatalf("queue = %v, want one track", trackTitles(res.Tracks))
	}
	track := res.Tracks[0]
	if track.AlbumArtist == nil || *track.AlbumArtist != "Car Artist" {
		t.Errorf("album_artist = %v, want Car Artist", track.AlbumArtist)
	}
	if track.AlbumYear == nil || *track.AlbumYear != 2022 {
		t.Errorf("album_year = %v, want 2022", track.AlbumYear)
	}
}

func TestCarSearchFallsBackToForgivingAlbumMatchesOnlyWithoutLiteralTracks(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	album, _ := f.seedAlbum(t, library, "music", []carTrack{{1, 2, "Risingson"}, {1, 1, "Angel"}})
	f.exec(`UPDATE media SET title = 'Mezzanine', album_artist = 'Massive Attack' WHERE id = $1`, album)
	angle, _ := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Other Song"}})
	f.exec(`UPDATE media SET title = 'Angle' WHERE id = $1`, angle)
	compilation, _ := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Teardrop"}})
	f.exec(`UPDATE media SET title = 'Best of Mezzanine' WHERE id = $1`, compilation)

	searchItems := func(term string) []carBrowseItem {
		recorder := f.do(t, http.MethodGet, "/api/car/browse?parent=search&q="+url.QueryEscape(term), "", f.viewerToken, false)
		var body struct {
			Items []carBrowseItem `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("car search %q answered %d: %s", term, recorder.Code, recorder.Body.String())
		}
		return body.Items
	}
	playable := func(items []carBrowseItem) []string {
		var titles []string
		for _, item := range items {
			if item.Playable {
				titles = append(titles, item.Title)
			}
		}
		return titles
	}

	if got := trackTitles(f.resolve(t, "search&q=mezanine", false).Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"Angel", "Risingson", "Teardrop"}) {
		t.Errorf("the spoken query mezanine queued %v, want the closer Mezzanine album in play order before Best of Mezzanine", got)
	}
	items := searchItems("massive atack")
	if !hasItemID(items, "artist/Massive Attack") {
		t.Errorf("browsing massive atack listed %v, want the artist", itemIDs(items))
	}
	if got := playable(items); fmt.Sprint(got) != fmt.Sprint([]string{"Angel", "Risingson"}) {
		t.Errorf("browsing massive atack listed the tracks %v, want the artist's album", got)
	}
	items = searchItems("angel")
	if got := playable(items); fmt.Sprint(got) != fmt.Sprint([]string{"Angel"}) || len(items) != 1 {
		t.Errorf("browsing angel listed %v, want the literal track and nothing from the album Angle", itemIDs(items))
	}
	if got := trackTitles(f.resolve(t, "search&q=angel", false).Tracks); fmt.Sprint(got) != fmt.Sprint([]string{"Angel"}) {
		t.Errorf("the spoken query angel queued %v, want the literal track alone", got)
	}
}

func (f *carFixture) listen(t *testing.T, fileID uuid.UUID, position float64, finished bool, at time.Time) {
	t.Helper()
	f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, watched, last_played_at)
	        VALUES ($1, $2, $3, $4, $5)`, f.viewer, fileID, position, finished, at)
}

func continued(items []carBrowseItem, book uuid.UUID) bool {
	for _, item := range items {
		if item.ID == "audiobook/"+book.String() && item.Group == "continue" {
			return true
		}
	}
	return false
}

func itemGroups(items []carBrowseItem) []string {
	got := make([]string, 0, len(items))
	for _, item := range items {
		got = append(got, item.ID+" "+item.Group)
	}
	return got
}

func TestCarRecentKeepsAStartedAudiobookHoweverManyAlbumsFollowed(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	book, chapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Chapter one"}, {1, 2, "Chapter two"}})
	started := time.Now().Add(-48 * time.Hour)
	f.listen(t, chapters[0], 42, false, started)
	for i := range 25 {
		_, songs := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Song"}})
		f.listen(t, songs[0], 30, false, started.Add(time.Duration(i+1)*time.Minute))
	}

	items := f.browse(t, "recent")
	if len(items) == 0 || items[0].ID != "audiobook/"+book.String() || items[0].Group != "continue" {
		t.Fatalf("the recent list came back as %v, want the started book first under continue", itemGroups(items))
	}
	if len(items[1:]) != 20 {
		t.Errorf("the recent group holds %d albums, want 20", len(items[1:]))
	}
	for _, item := range items[1:] {
		if item.Group != "recent" {
			t.Errorf("%s carries group %q, want recent", item.ID, item.Group)
		}
	}
}

func TestCarContinueHoldsOnlyStartedUnfinishedAudiobooks(t *testing.T) {
	cases := []struct {
		name      string
		positions []float64
		finished  []bool
		missing   []bool
		want      bool
	}{
		{"a book stopped inside its first chapter is continued", []float64{42, 0, 0}, []bool{false, false, false}, nil, true},
		{"a book between a finished and an untouched chapter is continued", []float64{600, 0, 0}, []bool{true, false, false}, nil, true},
		{"a book whose first chapter is marked finished at position zero is continued", []float64{0, 0, 0}, []bool{true, false, false}, nil, true},
		{"a finished book is not continued", []float64{600, 600, 600}, []bool{true, true, true}, nil, false},
		{"a book whose only unfinished chapter is missing is not continued",
			[]float64{600, 600, 0}, []bool{true, true, false}, []bool{false, false, true}, false},
		{"a book opened but never moved past zero is not continued", []float64{0, 0, 0}, []bool{false, false, false}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCarFixture(t)
			book, chapters := f.seedAlbum(t, f.seedAudioLibrary(t, true, true), "audiobook", []carTrack{
				{1, 1, "Chapter one"}, {1, 2, "Chapter two"}, {1, 3, "Chapter three"},
			})
			for i, chapter := range chapters {
				f.listen(t, chapter, tc.positions[i], tc.finished[i], time.Now())
				if tc.missing != nil && tc.missing[i] {
					f.exec(`UPDATE media_files SET missing_since = NOW() WHERE id = $1`, chapter)
				}
			}
			for _, parent := range []string{"recent", "audiobooks"} {
				items := f.browse(t, parent)
				if got := continued(items, book); got != tc.want {
					t.Errorf("under %s the book is continued=%v, want %v: %v", parent, got, tc.want, itemGroups(items))
				}
			}
		})
	}
}

func TestCarRecentNeverListsAnAudiobookTwice(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	now := time.Now()
	album, songs := f.seedAlbum(t, library, "music", []carTrack{{1, 1, "Song"}})
	f.listen(t, songs[0], 30, false, now.Add(-2*time.Hour))
	finished, finishedChapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Only chapter"}})
	f.listen(t, finishedChapters[0], 600, true, now.Add(-time.Hour))
	book, chapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Chapter one"}, {1, 2, "Chapter two"}})
	f.listen(t, chapters[0], 600, true, now.Add(-time.Minute))
	f.listen(t, chapters[1], 42, false, now)

	want := []string{
		"audiobook/" + book.String() + " continue",
		"album/" + finished.String() + " recent",
		"album/" + album.String() + " recent",
	}
	if got := itemGroups(f.browse(t, "recent")); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the recent list came back as %v, want %v", got, want)
	}
}

func TestCarContinueRespectsTheLibraryGrantAndKidsMode(t *testing.T) {
	cases := []struct {
		name        string
		granted     bool
		kidsAllowed bool
		kids        bool
		want        bool
	}{
		{"a book in a library the user was never granted stays hidden", false, true, false, false},
		{"a book outside the kids allow-list stays hidden in kids mode", true, false, true, false},
		{"a book on the kids allow-list is continued in kids mode", true, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCarFixture(t)
			book, chapters := f.seedAlbum(t, f.seedAudioLibrary(t, tc.granted, tc.kidsAllowed), "audiobook", []carTrack{
				{1, 1, "Chapter one"}, {1, 2, "Chapter two"},
			})
			f.listen(t, chapters[0], 42, false, time.Now())
			f.kids = tc.kids
			for _, parent := range []string{"recent", "audiobooks"} {
				items := f.browse(t, parent)
				if got := continued(items, book); got != tc.want {
					t.Errorf("under %s the book is continued=%v, want %v: %v", parent, got, tc.want, itemGroups(items))
				}
				for _, item := range items {
					if !tc.want && strings.HasSuffix(item.ID, book.String()) {
						t.Errorf("under %s the hidden book is listed as %s", parent, item.ID)
					}
				}
			}
		})
	}
}

func TestCarAudiobooksListStartedBooksFirst(t *testing.T) {
	cases := []struct {
		name    string
		started []string
		want    []string
	}{
		{"started books lead under continue, newest first, and the rest follow under all",
			[]string{"Charlie", "Bravo"}, []string{"Bravo continue", "Charlie continue", "Alpha all"}},
		{"nothing started keeps the plain order without groups", nil, []string{"Alpha ", "Bravo ", "Charlie "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCarFixture(t)
			library := f.seedAudioLibrary(t, true, true)
			firstChapter := map[string]uuid.UUID{}
			for _, title := range []string{"Charlie", "Alpha", "Bravo"} {
				book, chapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Chapter one"}, {1, 2, "Chapter two"}})
				f.exec(`UPDATE media SET title = $1 WHERE id = $2`, title, book)
				firstChapter[title] = chapters[0]
			}
			for i, title := range tc.started {
				f.listen(t, firstChapter[title], 42, false, time.Now().Add(time.Duration(i-len(tc.started))*time.Minute))
			}

			var got []string
			for _, item := range f.browse(t, "audiobooks") {
				got = append(got, item.Title+" "+item.Group)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("the audiobooks came back as %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCarListsWithoutSectionsCarryNoGroupField(t *testing.T) {
	f := newCarFixture(t)
	library := f.seedAudioLibrary(t, true, true)
	album := f.seedAlbumByArtist(t, library, "Portishead", "Dummy")
	var track uuid.UUID
	if err := f.db.QueryRow(`SELECT id FROM media_files WHERE media_id = $1`, album).Scan(&track); err != nil {
		t.Fatalf("read the seeded track: %v", err)
	}
	book, chapters := f.seedAlbum(t, library, "audiobook", []carTrack{{1, 1, "Chapter one"}, {1, 2, "Chapter two"}})
	f.listen(t, chapters[0], 42, false, time.Now())
	genre := uuid.New()
	f.exec(`INSERT INTO genres (id, name) VALUES ($1, $2)`, genre, "Trip hop "+genre.String())
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM genres WHERE id = $1`, genre) })
	f.exec(`INSERT INTO media_genres (media_id, genre_id) VALUES ($1, $2)`, album, genre)
	f.exec(`INSERT INTO favorite_tracks (user_id, media_file_id) VALUES ($1, $2)`, f.viewer, track)
	playlist := f.seedPlaylist(t, true, track)

	for _, parent := range []string{
		"root", "albums", "artists", "genres", "genre/" + genre.String(), "playlists", "favorites", "search&q=portishead",
		"artist/Portishead", "album/" + album.String(), "audiobook/" + book.String(), "playlist/" + playlist.String(),
	} {
		recorder := f.do(t, http.MethodGet, "/api/car/browse?parent="+parent, "", f.viewerToken, false)
		var body struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("browsing %s answered %d: %s", parent, recorder.Code, recorder.Body.String())
		}
		if len(body.Items) == 0 {
			t.Errorf("browsing %s listed nothing, so the check proves nothing", parent)
		}
		for _, item := range body.Items {
			if group, ok := item["group"]; ok {
				t.Errorf("browsing %s answered an item with group %s", parent, group)
			}
		}
	}
}
