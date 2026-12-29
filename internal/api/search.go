// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Global search, one answer with the titles, episodes, artists, tracks and people a term finds in the caller's libraries

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	searchTitleLimit   = 20
	searchTitleMax     = 100
	searchEpisodeLimit = 20
	searchArtistLimit  = 10
	searchTrackLimit   = 20
	searchPeopleLimit  = 12
)

type searchResponse struct {
	Media    []models.Media        `json:"media"`
	Episodes []episodeHit          `json:"episodes"`
	Artists  []musicArtistResponse `json:"artists"`
	Tracks   []MusicTrackResponse  `json:"tracks"`
	People   []personHit           `json:"people"`
	HasMore  searchGroups[bool]    `json:"has_more"`
	Limits   searchGroups[int]     `json:"limits"`
}

type searchGroups[T any] struct {
	Media    T `json:"media"`
	Episodes T `json:"episodes"`
	Artists  T `json:"artists"`
	Tracks   T `json:"tracks"`
	People   T `json:"people"`
}

// Named like an entry of Continue watching, so a client plays both the same way. Title and MediaID are those of the series
type episodeHit struct {
	ID                 uuid.UUID  `json:"id"`
	MediaFileID        uuid.UUID  `json:"media_file_id"`
	MediaID            uuid.UUID  `json:"media_id"`
	MediaType          string     `json:"media_type"`
	Title              string     `json:"title"`
	SeasonNumber       int        `json:"season_number"`
	EpisodeNumber      int        `json:"episode_number"`
	EpisodeTitle       string     `json:"episode_title"`
	StillURL           *string    `json:"still_url,omitempty"`
	PosterURL          *string    `json:"poster_url,omitempty"`
	BackdropURL        *string    `json:"backdrop_url,omitempty"`
	AirDate            *time.Time `json:"air_date,omitempty"`
	DurationSeconds    *float64   `json:"duration_seconds,omitempty"`
	CurrentTimeSeconds float64    `json:"current_time_seconds"`
	ProgressPercent    float64    `json:"progress_percent"`
	Watched            bool       `json:"watched"`
}

type personHit struct {
	ID           uuid.UUID `json:"id"`
	Name         string    `json:"name"`
	TMDBPersonID int64     `json:"tmdb_person_id,omitempty"`
	ProfileURL   *string   `json:"profile_url,omitempty"`
}

// Explicit groups select result categories, while types alone retains its title-only contract
func (s *Server) globalSearch(c *gin.Context) {
	term := strings.TrimSpace(c.Query("q"))
	if term == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Search query required"})
		return
	}
	limit, parseErr := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(searchTitleLimit)))
	if parseErr != nil || limit <= 0 {
		limit = searchTitleLimit
	}
	limit = min(limit, searchTitleMax)
	var err error
	res := searchResponse{
		Media: []models.Media{}, Episodes: []episodeHit{}, Artists: []musicArtistResponse{}, Tracks: []MusicTrackResponse{}, People: []personHit{},
		Limits: searchGroups[int]{Media: limit, Episodes: searchEpisodeLimit, Artists: searchArtistLimit, Tracks: searchTrackLimit, People: searchPeopleLimit},
	}
	typesParam := strings.TrimSpace(c.Query("types"))
	var types []string
	for kind := range strings.SplitSeq(typesParam, ",") {
		if kind = strings.TrimSpace(kind); slices.Contains(mediatype.AllTypes(), kind) {
			types = append(types, kind)
		}
	}
	everything := typesParam == ""
	groups := searchGroups[bool]{Media: true, Episodes: everything, Artists: everything, Tracks: everything, People: everything}
	if explicit, ok := c.GetQuery("groups"); ok {
		groups = searchGroups[bool]{}
		for group := range strings.SplitSeq(explicit, ",") {
			switch strings.TrimSpace(group) {
			case "media":
				groups.Media = true
			case "episodes":
				groups.Episodes = true
			case "artists":
				groups.Artists = true
			case "tracks":
				groups.Tracks = true
			case "people":
				groups.People = true
			default:
				c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid search group"})
				return
			}
		}
	}
	fuzzy := s.newFuzzySearch(c, term)
	if groups.Media && (typesParam == "" || len(types) > 0) {
		res.Media, err = s.searchTitles(c, fuzzy, term, types, limit+1)
		res.Media, res.HasMore.Media = searchWindow(res.Media, limit)
	}
	if err == nil && groups.Episodes {
		res.Episodes, err = s.searchEpisodes(c, term, searchEpisodeLimit+1)
		res.Episodes, res.HasMore.Episodes = searchWindow(res.Episodes, searchEpisodeLimit)
	}
	if err == nil && groups.Artists {
		res.Artists, err = s.searchArtists(c, fuzzy, term, searchArtistLimit+1)
		res.Artists, res.HasMore.Artists = searchWindow(res.Artists, searchArtistLimit)
	}
	if err == nil && groups.Tracks {
		res.Tracks, err = s.searchTracks(c, term, searchTrackLimit+1, false)
		res.Tracks, res.HasMore.Tracks = searchWindow(res.Tracks, searchTrackLimit)
	}
	if err == nil && groups.People {
		res.People, err = s.searchPeople(c, fuzzy, term, searchPeopleLimit+1)
		res.People, res.HasMore.People = searchWindow(res.People, searchPeopleLimit)
	}
	if err != nil {
		s.logDebug("search query failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not search"})
		return
	}
	c.JSON(http.StatusOK, res)
}

func searchWindow[T any](items []T, limit int) ([]T, bool) {
	if len(items) > limit {
		return items[:limit], true
	}
	return items, false
}

// Matches the title, or an audiobook's series. Titles that start with the term come first and forgiving matches last
func (s *Server) searchTitles(c *gin.Context, fuzzy *fuzzySearch, term string, types []string, limit int) ([]models.Media, error) {
	predicate, args := database.SearchPredicate([]string{"m.title", "CASE WHEN m.media_type = 'audiobook' THEN m.book_series END"}, 1, term)
	scope, args := s.titleScope(c, predicate, args, types)
	rank, rankArgs := database.SearchRank("m.title", len(args)+1, term)
	args = append(args, rankArgs...)
	query := `SELECT ` + mediaSelectColumns + scope +
		fmt.Sprintf(` ORDER BY %s, %s, m.id LIMIT $%d`, rank, sortExpr("title"), len(args)+1)
	titles, err := s.queryTitles(query, append(args, limit))
	if err != nil || len(titles) >= limit {
		return titles, err
	}
	ids, err := fuzzy.titleIDs(types, titles, limit-len(titles))
	if err != nil || len(ids) == 0 {
		return titles, err
	}
	more, err := s.titlesByID(c, ids, types)
	return append(titles, more...), err
}

// Starts at FROM, with the caller's grants, kids mode and types applied to predicate
func (s *Server) titleScope(c *gin.Context, predicate string, args []any, types []string) (string, []any) {
	scope := mediaListScope + " AND " + predicate
	if len(types) > 0 {
		scope += " AND m.media_type IN " + database.In(len(args)+1, len(types))
		args = database.Expand(args, types)
	}
	return s.appendContentFilters(c, scope, args, defaultMediaCols)
}

func (s *Server) queryTitles(query string, args []any) ([]models.Media, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := []models.Media{}
	for rows.Next() {
		m, err := scanMediaRow(rows)
		if err != nil {
			return nil, err
		}
		titles = append(titles, m)
	}
	return titles, rows.Err()
}

// Rereads the ranked ids through the full scope, which checks access a second time, and keeps their order
func (s *Server) titlesByID(c *gin.Context, ids []uuid.UUID, types []string) ([]models.Media, error) {
	scope, args := s.titleScope(c, "m.id IN "+database.In(1, len(ids)), database.Expand(nil, ids), types)
	return s.queryTitles(`SELECT `+mediaSelectColumns+scope+` ORDER BY `+listPosition("m.id", 1, len(ids)), args)
}

// Playable episodes only, the newest first where the title matches equally well
func (s *Server) searchEpisodes(c *gin.Context, term string, limit int) ([]episodeHit, error) {
	userID, _ := s.currentUserID(c)
	predicate, args := database.EpisodeSearchPredicate("te", 2, term)
	query := `
		SELECT te.id, mf.id, m.id, m.media_type, m.title, ts.season_number, te.episode_number, COALESCE(te.title, ''),
		       COALESCE(te.still_url, ''), m.poster_url, m.backdrop_url, te.air_date, mf.duration_seconds,
		       COALESCE(` + s.resumePositionExpr("ps", "m", "mf") + `, 0), COALESCE(ps.watched, FALSE)
		FROM tv_episodes te
		JOIN tv_seasons ts ON ts.id = te.season_id
		JOIN tv_series tvs ON tvs.id = ts.series_id
		JOIN media m ON m.id = tvs.media_id
		JOIN media_files mf ON mf.id = te.media_file_id
		LEFT JOIN playback_state ps ON ps.media_file_id = mf.id AND ps.user_id = $1
		WHERE mf.missing_since IS NULL
		  AND ` + predicate
	query, args = s.appendContentFilters(c, query, append([]any{userID}, args...), defaultMediaCols)
	rank, rankArgs := database.SearchRank("te.title", len(args)+1, term)
	query += fmt.Sprintf(` ORDER BY %s, te.air_date DESC NULLS LAST, te.id LIMIT %d`, rank, limit)
	rows, err := s.db.Query(query, append(args, rankArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	episodes := []episodeHit{}
	for rows.Next() {
		var hit episodeHit
		var still string
		var airDate sql.NullTime
		var duration sql.NullInt32
		if err := rows.Scan(&hit.ID, &hit.MediaFileID, &hit.MediaID, &hit.MediaType, &hit.Title, &hit.SeasonNumber, &hit.EpisodeNumber, &hit.EpisodeTitle,
			&still, &hit.PosterURL, &hit.BackdropURL, &airDate, &duration, &hit.CurrentTimeSeconds, &hit.Watched); err != nil {
			return nil, err
		}
		hit.StillURL = trimmedStringPtr(still)
		if airDate.Valid {
			hit.AirDate = &airDate.Time
		}
		if duration.Valid && duration.Int32 > 0 {
			seconds := float64(duration.Int32)
			hit.DurationSeconds = &seconds
			hit.ProgressPercent = progressPercent(hit.CurrentTimeSeconds, seconds)
		}
		episodes = append(episodes, hit)
	}
	return episodes, rows.Err()
}

func (s *Server) searchArtists(c *gin.Context, fuzzy *fuzzySearch, term string, limit int) ([]musicArtistResponse, error) {
	artists, err := s.musicArtistPage(c, nil, term, limit, 0)
	if err != nil || len(artists) >= limit {
		return artists, err
	}
	keys, err := fuzzy.artistKeys(artists, limit-len(artists))
	if err != nil || len(keys) == 0 {
		return artists, err
	}
	more, err := s.musicArtistsByKey(c, keys)
	return append(artists, more...), err
}

// The car shows no album cards, so byAlbum also finds a track by its album or album artist and includes audiobook chapters
func (s *Server) searchTracks(c *gin.Context, term string, limit int, byAlbum bool) ([]MusicTrackResponse, error) {
	term = strings.TrimSpace(term)
	if term == "" {
		return []MusicTrackResponse{}, nil
	}
	var extraColumns []string
	kinds := "m.media_type = 'music'"
	if byAlbum {
		extraColumns = []string{"m.title", "m.album_artist"}
		kinds = "m.media_type IN " + mediatype.AudioSQL
	}
	predicate, args := database.TrackSearchPredicate("mf", 1, term, extraColumns...)
	query := `
		SELECT ` + musicTrackColumns + `
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE ` + kinds + `
		  AND mf.missing_since IS NULL
		  AND ` + predicate
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	if byAlbum {
		var ranks []string
		for _, column := range []string{"mf.title", "m.title", "m.album_artist"} {
			rank, rankArgs := database.SearchRank(column, len(args)+1, term)
			args = append(args, rankArgs...)
			ranks = append(ranks, rank)
		}
		query += ` ORDER BY LEAST(` + strings.Join(ranks, ", ") + `), m.title, ` + mediatype.PartOrderBy("mf")
	} else {
		rank, rankArgs := database.SearchRank("mf.title", len(args)+1, term)
		args = append(args, rankArgs...)
		query += " ORDER BY " + rank + ", mf.title, mf.id"
	}
	query += ` LIMIT ` + strconv.Itoa(limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMusicTrackRows(rows)
}

// Only people credited on a title the caller may access, names that start with the term first and forgiving matches last
func (s *Server) searchPeople(c *gin.Context, fuzzy *fuzzySearch, term string, limit int) ([]personHit, error) {
	predicate, args := database.SearchPredicate([]string{"p.name"}, 1, term)
	scope, args := s.peopleScope(c, predicate, args)
	rank, rankArgs := database.SearchRank("p.name", len(args)+1, term)
	args = append(args, rankArgs...)
	people, err := s.queryPeople(personHitColumns+scope+fmt.Sprintf(` ORDER BY %s, p.name, p.id LIMIT %d`, rank, limit), args)
	if err != nil || len(people) >= limit {
		return people, err
	}
	ids, err := fuzzy.personIDs(people, limit-len(people))
	if err != nil || len(ids) == 0 {
		return people, err
	}
	scope, args = s.peopleScope(c, "p.id IN "+database.In(1, len(ids)), database.Expand(nil, ids))
	more, err := s.queryPeople(personHitColumns+scope+` ORDER BY `+listPosition("p.id", 1, len(ids)), args)
	return append(people, more...), err
}

const personHitColumns = `SELECT p.id, p.name, COALESCE(p.tmdb_person_id, 0), COALESCE(p.profile_path, '')`

// Starts at FROM and keeps the people credited on a title the caller may access
func (s *Server) peopleScope(c *gin.Context, predicate string, args []any) (string, []any) {
	query := `
		FROM people p
		WHERE ` + predicate + `
		  AND EXISTS (
		      SELECT 1 FROM media_cast mc
		      JOIN media m ON m.id = mc.media_id
		      WHERE mc.person_id = p.id
	`
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	return query + ")", args
}

func (s *Server) queryPeople(query string, args []any) ([]personHit, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	people := []personHit{}
	for rows.Next() {
		var hit personHit
		var profilePath string
		if err := rows.Scan(&hit.ID, &hit.Name, &hit.TMDBPersonID, &profilePath); err != nil {
			return nil, err
		}
		hit.ProfileURL = profileAssetURL(profilePath)
		people = append(people, hit)
	}
	return people, rows.Err()
}
