// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Second search stage that forgives typos and abbreviations once the literal search comes up short

package api

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type fuzzyTitle struct {
	id          uuid.UUID
	title       string
	series      string
	mediaType   string
	albumArtist string
}

func (t fuzzyTitle) seriesName() string {
	if mediatype.IsAudiobook(t.mediaType) {
		return t.series
	}
	return ""
}

// Key is the folded name the artist list groups by, name one stored spelling of it
type fuzzyArtist struct {
	key  string
	name string
}

type fuzzyPerson struct {
	id   uuid.UUID
	name string
}

// Candidates load at most once per request and only for a group that needs them, through the scope of the literal search
type fuzzySearch struct {
	server        *Server
	c             *gin.Context
	query         *database.FuzzyQuery
	decided       bool
	runs          bool
	titles        []fuzzyTitle
	titlesLoaded  bool
	artists       []fuzzyArtist
	artistsLoaded bool
	people        []fuzzyPerson
	peopleLoaded  bool
}

func (s *Server) newFuzzySearch(c *gin.Context, term string) *fuzzySearch {
	return &fuzzySearch{server: s, c: c, query: database.NewFuzzyQuery(term)}
}

// One word that some visible title, artist or person carries whole is taken as typed
func (f *fuzzySearch) active() (bool, error) {
	if f.decided {
		return f.runs, nil
	}
	if f.query.Runs() && f.query.SingleWord() {
		titles, err := f.loadTitles()
		if err != nil {
			return false, err
		}
		people, err := f.loadPeople()
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(titles, func(t fuzzyTitle) bool {
			return f.query.HasWholeWord(t.title) || f.query.HasWholeWord(t.series) || f.query.HasWholeWord(t.albumArtist)
		}) || slices.ContainsFunc(people, func(p fuzzyPerson) bool { return f.query.HasWholeWord(p.name) }) {
			f.query.Exact()
		}
	}
	f.decided, f.runs = true, f.query.Runs()
	return f.runs, nil
}

func (f *fuzzySearch) loadTitles() ([]fuzzyTitle, error) {
	if f.titlesLoaded {
		return f.titles, nil
	}
	scope, args := f.server.titleScope(f.c, "TRUE", nil, nil)
	titles, err := cachedCandidates(&f.server.searchCandidates, "titles", scope, args, func() ([]fuzzyTitle, error) {
		rows, err := f.server.db.Query(`SELECT m.id, m.title, COALESCE(m.book_series, ''), m.media_type, COALESCE(m.album_artist, '')`+scope, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		titles := []fuzzyTitle{}
		for rows.Next() {
			var t fuzzyTitle
			if err := rows.Scan(&t.id, &t.title, &t.series, &t.mediaType, &t.albumArtist); err != nil {
				return nil, err
			}
			titles = append(titles, t)
		}
		return titles, rows.Err()
	})
	if err != nil {
		return nil, err
	}
	f.titles, f.titlesLoaded = titles, true
	return titles, nil
}

func (f *fuzzySearch) loadArtists() ([]fuzzyArtist, error) {
	if f.artistsLoaded {
		return f.artists, nil
	}
	scope, args := f.server.musicArtistScope(f.c, nil, "")
	artists, err := cachedCandidates(&f.server.searchCandidates, "artists", scope, args, func() ([]fuzzyArtist, error) {
		rows, err := f.server.db.Query(`SELECT DISTINCT `+artistGroupExpr()+`, m.album_artist`+scope, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		artists := []fuzzyArtist{}
		for rows.Next() {
			var a fuzzyArtist
			if err := rows.Scan(&a.key, &a.name); err != nil {
				return nil, err
			}
			artists = append(artists, a)
		}
		return artists, rows.Err()
	})
	if err != nil {
		return nil, err
	}
	f.artists, f.artistsLoaded = artists, true
	return artists, nil
}

func (f *fuzzySearch) loadPeople() ([]fuzzyPerson, error) {
	if f.peopleLoaded {
		return f.people, nil
	}
	scope, args := f.server.peopleScope(f.c, "TRUE", nil)
	people, err := cachedCandidates(&f.server.searchCandidates, "people", scope, args, func() ([]fuzzyPerson, error) {
		rows, err := f.server.db.Query(`SELECT p.id, p.name`+scope, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		people := []fuzzyPerson{}
		for rows.Next() {
			var p fuzzyPerson
			if err := rows.Scan(&p.id, &p.name); err != nil {
				return nil, err
			}
			people = append(people, p)
		}
		return people, rows.Err()
	})
	if err != nil {
		return nil, err
	}
	f.people, f.peopleLoaded = people, true
	return people, nil
}

func (f *fuzzySearch) bestMatch(values ...string) (database.FuzzyScore, bool) {
	var best database.FuzzyScore
	found := false
	for _, value := range values {
		if value == "" {
			continue
		}
		if score, ok := f.query.Match(value); ok && (!found || score.Compare(best) < 0) {
			best, found = score, true
		}
	}
	return best, found
}

// Name holds the search key of the displayed name and tie the id, the two tie-breaks after the score
type fuzzyHit[T any] struct {
	item  T
	score database.FuzzyScore
	name  string
	tie   string
}

func compareFuzzyHits[T any](a, b fuzzyHit[T]) int {
	return cmp.Or(a.score.Compare(b.score), strings.Compare(a.name, b.name), strings.Compare(a.tie, b.tie))
}

func bestFuzzyHits[T any](hits []fuzzyHit[T], n int) []T {
	slices.SortFunc(hits, compareFuzzyHits)
	items := make([]T, 0, min(n, len(hits)))
	for _, hit := range hits[:min(n, len(hits))] {
		items = append(items, hit.item)
	}
	return items
}

func (f *fuzzySearch) titleIDs(types []string, returned []models.Media, n int) ([]uuid.UUID, error) {
	if ok, err := f.active(); !ok || err != nil {
		return nil, err
	}
	titles, err := f.loadTitles()
	if err != nil {
		return nil, err
	}
	skip := map[uuid.UUID]bool{}
	for _, m := range returned {
		skip[m.ID] = true
	}
	var hits []fuzzyHit[uuid.UUID]
	for _, t := range titles {
		if skip[t.id] || len(types) > 0 && !slices.Contains(types, t.mediaType) {
			continue
		}
		if score, ok := f.bestMatch(t.title, t.seriesName()); ok {
			hits = append(hits, fuzzyHit[uuid.UUID]{item: t.id, score: score, name: database.SearchKey(t.title), tie: t.id.String()})
		}
	}
	return bestFuzzyHits(hits, n), nil
}

// Returned names are display spellings, so a group is skipped when any of its spellings was returned
func (f *fuzzySearch) artistKeys(returned []musicArtistResponse, n int) ([]string, error) {
	if ok, err := f.active(); !ok || err != nil {
		return nil, err
	}
	artists, err := f.loadArtists()
	if err != nil {
		return nil, err
	}
	shown := map[string]bool{}
	for _, a := range returned {
		shown[a.Name] = true
	}
	skip := map[string]bool{}
	for _, a := range artists {
		if shown[a.name] {
			skip[a.key] = true
		}
	}
	best := map[string]fuzzyHit[string]{}
	for _, a := range artists {
		if skip[a.key] {
			continue
		}
		score, ok := f.query.Match(a.name)
		if !ok {
			continue
		}
		hit := fuzzyHit[string]{item: a.key, score: score, name: database.SearchKey(a.name), tie: a.key}
		if current, seen := best[a.key]; !seen || compareFuzzyHits(hit, current) < 0 {
			best[a.key] = hit
		}
	}
	return bestFuzzyHits(slices.Collect(maps.Values(best)), n), nil
}

func (f *fuzzySearch) personIDs(returned []personHit, n int) ([]uuid.UUID, error) {
	if ok, err := f.active(); !ok || err != nil {
		return nil, err
	}
	people, err := f.loadPeople()
	if err != nil {
		return nil, err
	}
	skip := map[uuid.UUID]bool{}
	for _, p := range returned {
		skip[p.ID] = true
	}
	var hits []fuzzyHit[uuid.UUID]
	for _, p := range people {
		if skip[p.id] {
			continue
		}
		if score, ok := f.query.Match(p.name); ok {
			hits = append(hits, fuzzyHit[uuid.UUID]{item: p.id, score: score, name: database.SearchKey(p.name), tie: p.id.String()})
		}
	}
	return bestFuzzyHits(hits, n), nil
}

// Tracks of the albums and books whose title, series or album artist matches, best album first and each in play order
func (f *fuzzySearch) carTracks(limit int) ([]MusicTrackResponse, error) {
	if ok, err := f.active(); !ok || err != nil {
		return []MusicTrackResponse{}, err
	}
	titles, err := f.loadTitles()
	if err != nil {
		return nil, err
	}
	var hits []fuzzyHit[uuid.UUID]
	for _, t := range titles {
		if !mediatype.IsAlbum(t.mediaType) {
			continue
		}
		if score, ok := f.bestMatch(t.title, t.seriesName(), t.albumArtist); ok {
			hits = append(hits, fuzzyHit[uuid.UUID]{item: t.id, score: score, name: database.SearchKey(t.title), tie: t.id.String()})
		}
	}
	albums := bestFuzzyHits(hits, limit)
	if len(albums) == 0 {
		return []MusicTrackResponse{}, nil
	}
	query := `
		SELECT ` + musicTrackColumns + `
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE m.id IN ` + database.In(1, len(albums)) + `
		  AND mf.missing_since IS NULL
		  AND m.media_type IN ` + mediatype.AudioSQL
	query, args := f.server.appendContentFilters(f.c, query, database.Expand(nil, albums), defaultMediaCols)
	query += ` ORDER BY ` + listPosition("m.id", 1, len(albums)) + `, ` + mediatype.PartOrderBy("mf") + fmt.Sprintf(` LIMIT %d`, limit)
	return f.server.carTracks(query, args)
}

// Orders rows by where expr appears among the parameters from $start on, which an IN list has already bound
func listPosition(expr string, start, n int) string {
	var order strings.Builder
	order.WriteString("CASE ")
	order.WriteString(expr)
	for i := range n {
		fmt.Fprintf(&order, " WHEN $%d THEN %d", start+i, i)
	}
	order.WriteString(" END")
	return order.String()
}
