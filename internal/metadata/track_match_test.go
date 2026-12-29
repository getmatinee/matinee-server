// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the track matcher behind playlist syncs and the ghost re-check

package metadata

import (
	"context"
	"database/sql"
	"testing"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

type trackFixture struct {
	t       *testing.T
	db      *sql.DB
	library uuid.UUID
}

func newTrackFixture(t *testing.T) *trackFixture {
	t.Helper()
	f := &trackFixture{t: t, db: dbtest.Open(t), library: uuid.New()}
	if _, err := f.db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'tm-scratch', 'music')`, f.library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, f.library) })
	return f
}

type seededTrack struct {
	title, artist, album, albumArtist, isrc string
	duration                                int
}

func (f *trackFixture) seed(s seededTrack) string {
	f.t.Helper()
	mediaID, fileID := uuid.New(), uuid.New()
	if _, err := f.db.Exec(`INSERT INTO media (id, library_id, title, media_type, album_artist) VALUES ($1, $2, $3, 'music', NULLIF($4, ''))`,
		mediaID, f.library, s.album, s.albumArtist); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO media_files (id, media_id, file_path, title, artist, duration_seconds, isrc)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, 0), NULLIF($7, ''))`,
		fileID, mediaID, "music/"+fileID.String()+".flac", s.title, s.artist, s.duration, s.isrc); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM media WHERE id = $1`, mediaID) })
	return fileID.String()
}

func (f *trackFixture) match(q TrackQuery) string {
	f.t.Helper()
	id, err := MatchTrack(context.Background(), f.db, q)
	if err != nil {
		f.t.Fatalf("match %q: %v", q.Title, err)
	}
	return id
}

func TestMatchTrackRejectsWhatOnlyLooksAlike(t *testing.T) {
	f := newTrackFixture(t)
	f.seed(seededTrack{title: "Homecoming", artist: "Kanye West", album: "Graduation", duration: 203})
	f.seed(seededTrack{title: "Home (Live)", artist: "Phillip Phillips", album: "Live", duration: 210})
	f.seed(seededTrack{title: "Home", artist: "Cassia", album: "Replica", duration: 211})
	f.seed(seededTrack{title: "Home", artist: "Phillip Phillips", album: "The World from the Side of the Moon", duration: 260})
	cases := []struct {
		name string
		q    TrackQuery
	}{
		{"a longer title is another song", TrackQuery{Title: "Home", Artists: []string{"Kanye West"}}},
		{"a live file is not the studio recording", TrackQuery{Title: "Home", Artists: []string{"Phillip Phillips"}, DurationSeconds: 210}},
		{"an artist inside another name is another artist", TrackQuery{Title: "Home", Artists: []string{"Sia"}}},
		{"a duration forty seconds off is another recording", TrackQuery{Title: "Home", Artists: []string{"Phillip Phillips"}, DurationSeconds: 220}},
		{"no artist at all is no match", TrackQuery{Title: "Home"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if id := f.match(tc.q); id != "" {
				t.Errorf("matched %s, want a ghost", id)
			}
		})
	}
}

func TestMatchTrackAcceptsTheSameRecording(t *testing.T) {
	f := newTrackFixture(t)
	isrc := f.seed(seededTrack{title: "Totally Renamed", artist: "Someone Else", album: "X", isrc: "GBUM71029604", duration: 100})
	remastered := f.seed(seededTrack{title: "Bohemian Rhapsody (Remastered 2011)", artist: "Queen", album: "A Night at the Opera", duration: 355})
	albumArtistOnly := f.seed(seededTrack{title: "Somebody to Love", albumArtist: "Queen", album: "A Day at the Races", duration: 296})
	featured := f.seed(seededTrack{title: "Under Pressure", artist: "Queen feat. David Bowie", album: "Hot Space", duration: 248})
	live := f.seed(seededTrack{title: "We Will Rock You - Live", artist: "Queen", album: "Live Killers", duration: 200})
	cases := []struct {
		name string
		q    TrackQuery
		want string
	}{
		{"the ISRC wins whatever the tags say", TrackQuery{Title: "Bohemian Rhapsody", Artists: []string{"Queen"}, ISRC: "gb-um7-10-29604"}, isrc},
		{"a remaster marker counts for nothing", TrackQuery{Title: "Bohemian Rhapsody - 2011 Remaster", Artists: []string{"Queen"}, DurationSeconds: 354}, remastered},
		{"the album artist stands in for a file without an artist", TrackQuery{Title: "Somebody to Love", Artists: []string{"Queen"}}, albumArtistOnly},
		{"a featured credit in the title is an artist", TrackQuery{Title: "Under Pressure (feat. David Bowie)", Artists: []string{"Queen"}, Album: "Hot Space"}, featured},
		{"the featured artist alone agrees too", TrackQuery{Title: "Under Pressure", Artists: []string{"David Bowie"}}, featured},
		{"a live marker in brackets meets one after a dash", TrackQuery{Title: "We Will Rock You (Live)", Artists: []string{"Queen"}}, live},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if id := f.match(tc.q); id != tc.want {
				t.Errorf("matched %q, want %s", id, tc.want)
			}
		})
	}
}

func TestMatchTrackRanksTheClosestDurationThenTheAlbum(t *testing.T) {
	f := newTrackFixture(t)
	long := f.seed(seededTrack{title: "Africa", artist: "Toto", album: "Toto IV", duration: 295})
	edit := f.seed(seededTrack{title: "Africa", artist: "Toto", album: "Greatest Hits", duration: 285})
	if id := f.match(TrackQuery{Title: "Africa", Artists: []string{"Toto"}, DurationSeconds: 286, Album: "Toto IV"}); id != edit {
		t.Errorf("matched %q, want the file whose duration is closest", id)
	}
	if id := f.match(TrackQuery{Title: "Africa", Artists: []string{"Toto"}, Album: "Toto IV"}); id != long {
		t.Errorf("matched %q, want the file from the named album when no duration is known", id)
	}
}

func TestMatchTrackHonorsTheViewerGrants(t *testing.T) {
	f := newTrackFixture(t)
	fileID := f.seed(seededTrack{title: "Roxanne", artist: "The Police", album: "Outlandos d'Amour", duration: 193})
	viewer := uuid.New()
	if _, err := f.db.Exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		viewer, "tm-"+viewer.String(), "tm-"+viewer.String()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, viewer) })
	q := TrackQuery{Title: "Roxanne", Artists: []string{"The Police"}, Viewer: viewer.String()}
	if id := f.match(q); id != "" {
		t.Errorf("matched %s in a library the viewer has no grant on", id)
	}
	if _, err := f.db.Exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, f.library, viewer); err != nil {
		t.Fatal(err)
	}
	if id := f.match(q); id != fileID {
		t.Errorf("matched %q after the grant, want %s", id, fileID)
	}
}

func TestSplitTrackTitle(t *testing.T) {
	cases := []struct {
		title    string
		core     string
		markers  []string
		featured []string
	}{
		{"Shut Your Mouth", "shut your mouth", nil, nil},
		{"Song - Live at Wembley", "song", []string{"live at wembley"}, nil},
		{"Song (Instrumental Version)", "song", []string{"instrumental"}, nil},
		{"Song - Radio Edit", "song", nil, nil},
		{"Song (Deluxe Edition) [Remastered 2009]", "song", nil, nil},
		{"Song (feat. A, B & C)", "song", nil, []string{"A", "B", "C"}},
		{"Song ft. Someone - Remix", "song", []string{"remix"}, []string{"Someone"}},
		{"Song (From \"Frozen\")", "song", []string{"from frozen"}, nil},
	}
	for _, tc := range cases {
		got := splitTrackTitle(tc.title)
		if got.core != tc.core || !sameMarkers(got.markers, tc.markers) || len(got.featured) != len(tc.featured) {
			t.Errorf("%q = core %q markers %v featured %v, want %q %v %v", tc.title, got.core, got.markers, got.featured, tc.core, tc.markers, tc.featured)
			continue
		}
		for i := range tc.featured {
			if got.featured[i] != tc.featured[i] {
				t.Errorf("%q featured %v, want %v", tc.title, got.featured, tc.featured)
			}
		}
	}
}

func TestSearchAliasesDoNotChooseAnotherRecording(t *testing.T) {
	f := newTrackFixture(t)
	id := f.seed(seededTrack{title: "Gro\u00dfe Liebe", artist: "Example Artist", album: "Album", duration: 200})
	predicate, args := database.TrackSearchPredicate("mf", 1, "grosse liebe")
	var candidates int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM media_files mf WHERE `+predicate, args...).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	if candidates != 1 {
		t.Fatal("the tolerant search did not expose its candidate")
	}
	if got := f.match(TrackQuery{Title: "Grosse Liebe", Artists: []string{"Example Artist"}, DurationSeconds: 200}); got != "" {
		t.Fatalf("a search alias selected recording %s", got)
	}
	if got := f.match(TrackQuery{Title: "Gro\u00dfe Liebe", Artists: []string{"Example Artist"}, DurationSeconds: 200}); got != id {
		t.Fatalf("the exact recording disappeared: %q", got)
	}
}
