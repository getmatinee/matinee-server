// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Car browse catalog for Android Auto and CarPlay, whose item ids double as the play commands the car hands back

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type carBrowseItem struct {
	ID        string  `json:"id"`
	Key       string  `json:"key,omitempty"`
	Title     string  `json:"title"`
	Subtitle  *string `json:"subtitle,omitempty"`
	PosterURL *string `json:"poster_url,omitempty"`
	Playable  bool    `json:"playable"`
	Browsable bool    `json:"browsable"`
	Group     string  `json:"group,omitempty"`
}

// Clients title a section after the group of its items, and only the recent and audiobook lists set one
const (
	carGroupContinue = "continue"
	carGroupRecent   = "recent"
	carGroupAll      = "all"
)

// Head units cannot usefully scroll further, and the cap keeps a huge playlist from a multi-megabyte answer
const carTrackLimit = 500

func (s *Server) carBrowse(c *gin.Context) {
	parent := c.DefaultQuery("parent", "root")
	var items []carBrowseItem
	var err error

	switch {
	case parent == "root":
		items = carRootCategories()
	case parent == "recent":
		items, err = s.carRecentAlbums(c)
	case parent == "albums":
		items, err = s.carAlbumList(c, "music", "album/", false, carAlbumFilter{})
	case parent == "artists":
		items, err = s.carArtists(c)
	case parent == "genres":
		items, err = s.carGenres(c)
	case parent == "search":
		items, err = s.carSearchItems(c, c.Query("q"))
	case parent == "audiobooks":
		items, err = s.carAudiobooks(c)
	case parent == "playlists":
		items, err = s.carPlaylists(c)
	case parent == "favorites":
		items, err = s.carFavoriteItems(c)
	case strings.HasPrefix(parent, "artist/"):
		items, err = s.carArtistAlbums(c, strings.TrimPrefix(parent, "artist/"))
	case strings.HasPrefix(parent, "genre/"):
		items, err = s.carGenreAlbums(c, strings.TrimPrefix(parent, "genre/"))
	case strings.HasPrefix(parent, "album/"):
		items, err = s.carAlbumItems(c, "album", strings.TrimPrefix(parent, "album/"))
	case strings.HasPrefix(parent, "audiobook/"):
		items, err = s.carAlbumItems(c, "audiobook", strings.TrimPrefix(parent, "audiobook/"))
	case strings.HasPrefix(parent, "playlist/"):
		items, err = s.carPlaylistItems(c, strings.TrimPrefix(parent, "playlist/"))
	default:
		items = []carBrowseItem{}
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if items == nil {
		items = []carBrowseItem{}
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// Clients translate key into their localized label and fall back to the title
func carRootCategories() []carBrowseItem {
	return []carBrowseItem{
		{ID: "recent", Key: "recent", Title: "Recently played", Browsable: true},
		{ID: "albums", Key: "albums", Title: "Albums", Browsable: true},
		{ID: "artists", Key: "artists", Title: "Artists", Browsable: true},
		{ID: "genres", Key: "genres", Title: "Genres", Browsable: true},
		{ID: "playlists", Key: "playlists", Title: "Playlists", Browsable: true},
		{ID: "audiobooks", Key: "audiobooks", Title: "Audiobooks", Browsable: true},
		{ID: "favorites", Key: "favorites", Title: "Favorite tracks", Browsable: true},
	}
}

// Books in progress lead under continue, so one cannot drop out of the car behind twenty newer albums
func (s *Server) carRecentAlbums(c *gin.Context) ([]carBrowseItem, error) {
	userID, ok := s.currentUserID(c)
	if !ok {
		return []carBrowseItem{}, nil
	}
	started, err := s.carStartedAudiobooks(c)
	if err != nil {
		return nil, err
	}
	query, args := carWithout(`
		SELECT m.id, m.title, m.album_artist, m.poster_url
		FROM playback_state ps
		JOIN media_files mf ON ps.media_file_id = mf.id
		JOIN media m ON mf.media_id = m.id
		WHERE ps.user_id = $1 AND ps.last_played_at IS NOT NULL
		  AND m.media_type IN `+mediatype.AudioSQL+` AND `+accessPredicate(c, defaultMediaCols, 1),
		[]any{userID}, started)
	recent, err := s.carAlbumRows(query+` GROUP BY m.id ORDER BY MAX(ps.last_played_at) DESC LIMIT 20`, args, "album/", true)
	if err != nil {
		return nil, err
	}
	return append(started, carInGroup(recent, carGroupRecent)...), nil
}

// Without a book in progress the list keeps its plain order and no item carries a group
func (s *Server) carAudiobooks(c *gin.Context) ([]carBrowseItem, error) {
	started, err := s.carStartedAudiobooks(c)
	if err != nil {
		return nil, err
	}
	rest, err := s.carAlbumList(c, "audiobook", "audiobook/", true, carAlbumFilter{without: started})
	if err != nil || len(started) == 0 {
		return rest, err
	}
	return append(started, carInGroup(rest, carGroupAll)...), nil
}

// Started means some file has a position above zero or is finished, and unfinished means some present file is not
func (s *Server) carStartedAudiobooks(c *gin.Context) ([]carBrowseItem, error) {
	userID, ok := s.currentUserID(c)
	if !ok {
		return []carBrowseItem{}, nil
	}
	items, err := s.carAlbumRows(`
		SELECT m.id, m.title, m.album_artist, m.poster_url
		FROM playback_state ps
		JOIN media_files mf ON ps.media_file_id = mf.id
		JOIN media m ON mf.media_id = m.id
		WHERE ps.user_id = $1 AND m.media_type = 'audiobook'
		  AND EXISTS (
			SELECT 1 FROM media_files mfu
			LEFT JOIN playback_state psu ON psu.media_file_id = mfu.id AND psu.user_id = $1
			WHERE mfu.media_id = m.id AND mfu.missing_since IS NULL AND COALESCE(psu.watched, FALSE) = FALSE
		  )
		  AND `+accessPredicate(c, defaultMediaCols, 1)+`
		GROUP BY m.id
		HAVING SUM(CASE WHEN ps.current_time_seconds > 0 OR ps.watched = TRUE THEN 1 ELSE 0 END) > 0
		ORDER BY MAX(ps.last_played_at) DESC NULLS LAST, m.id
		LIMIT 20
	`, []any{userID}, "audiobook/", true)
	if err != nil {
		return nil, err
	}
	return carInGroup(items, carGroupContinue), nil
}

func carInGroup(items []carBrowseItem, group string) []carBrowseItem {
	for i := range items {
		items[i].Group = group
	}
	return items
}

// Listed item ids end in their media id, which the query then leaves out so no book shows twice in one answer
func carWithout(query string, args []any, listed []carBrowseItem) (string, []any) {
	if len(listed) == 0 {
		return query, args
	}
	ids := make([]string, 0, len(listed))
	for _, item := range listed {
		ids = append(ids, item.ID[strings.LastIndexByte(item.ID, '/')+1:])
	}
	return query + " AND m.id NOT IN " + database.In(len(args)+1, len(ids)), database.Expand(args, ids)
}

// Artist matches the way the web artist page does, and the zero value lists every album of the type
type carAlbumFilter struct {
	artist  string
	genreID uuid.UUID
	without []carBrowseItem
}

func (s *Server) carAlbumList(c *gin.Context, mediaType, idPrefix string, playable bool, filter carAlbumFilter) ([]carBrowseItem, error) {
	query := `
		SELECT m.id, m.title, m.album_artist, m.poster_url
		FROM media m
		WHERE m.media_type = $1
	`
	args := []any{mediaType}
	if filter.artist != "" {
		query += fmt.Sprintf(" AND "+artistGroupExpr()+" = $%d", len(args)+1)
		args = append(args, strings.ToLower(filter.artist))
	}
	if filter.genreID != uuid.Nil {
		query += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM media_genres mg WHERE mg.media_id = m.id AND mg.genre_id = $%d)", len(args)+1)
		args = append(args, filter.genreID)
	}
	query, args = carWithout(query, args, filter.without)
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	if mediaType == "audiobook" {
		query += ` ORDER BY COALESCE(m.book_number, 999999), ` + sortExpr("title")
	} else {
		query += ` ORDER BY ` + sortExpr("title")
	}
	return s.carAlbumRows(query+` LIMIT 500`, args, idPrefix, playable)
}

// The query selects the media id, title, album artist and poster in that order
func (s *Server) carAlbumRows(query string, args []any, idPrefix string, playable bool) ([]carBrowseItem, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []carBrowseItem{}
	for rows.Next() {
		var id uuid.UUID
		var title string
		var artist, poster *string
		if err := rows.Scan(&id, &title, &artist, &poster); err != nil {
			s.logDebug("car browse: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, carBrowseItem{
			ID: idPrefix + id.String(), Title: title, Subtitle: artist, PosterURL: poster,
			Playable: playable, Browsable: !playable,
		})
	}
	return items, rows.Err()
}

const carSearchArtistLimit = 20

// Artists have no id of their own, so the name carries it and an artist row is never playable
func (s *Server) carArtists(c *gin.Context) ([]carBrowseItem, error) {
	artists, err := s.musicArtistPage(c, nil, "", carTrackLimit, 0)
	if err != nil {
		return nil, err
	}
	return carArtistItems(artists), nil
}

func carArtistItems(artists []musicArtistResponse) []carBrowseItem {
	items := make([]carBrowseItem, 0, len(artists))
	for _, a := range artists {
		items = append(items, carBrowseItem{
			ID: "artist/" + a.Name, Title: a.Name, PosterURL: a.PosterURL, Browsable: true,
		})
	}
	return items
}

func (s *Server) carArtistAlbums(c *gin.Context, name string) ([]carBrowseItem, error) {
	if strings.TrimSpace(name) == "" {
		return []carBrowseItem{}, nil
	}
	return s.carAlbumList(c, "music", "album/", false, carAlbumFilter{artist: name})
}

func (s *Server) carGenres(c *gin.Context) ([]carBrowseItem, error) {
	scope := `
		FROM genres g
		JOIN media_genres mg ON mg.genre_id = g.id
		JOIN media m ON m.id = mg.media_id
		WHERE m.media_type = 'music'
	`
	scope, args := s.appendContentFilters(c, scope, nil, defaultMediaCols)
	rows, err := s.db.Query(`SELECT DISTINCT g.id, g.name `+scope+` ORDER BY g.name LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []carBrowseItem{}
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			s.logDebug("car browse: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, carBrowseItem{ID: "genre/" + id.String(), Title: name, Browsable: true})
	}
	return items, rows.Err()
}

func (s *Server) carGenreAlbums(c *gin.Context, id string) ([]carBrowseItem, error) {
	genreID, err := uuid.Parse(id)
	if err != nil {
		return []carBrowseItem{}, nil
	}
	return s.carAlbumList(c, "music", "album/", false, carAlbumFilter{genreID: genreID})
}

// Artists come first since one stands for a whole body of work, and track ids point into their album
func (s *Server) carSearchItems(c *gin.Context, query string) ([]carBrowseItem, error) {
	term := strings.TrimSpace(query)
	if term == "" {
		return []carBrowseItem{}, nil
	}
	fuzzy := s.newFuzzySearch(c, term)
	artists, err := s.searchArtists(c, fuzzy, term, carSearchArtistLimit)
	if err != nil {
		return nil, err
	}
	tracks, err := s.carSearchTracks(c, fuzzy, term)
	if err != nil {
		return nil, err
	}
	return append(carArtistItems(artists), carTrackItems(tracks, func(t MusicTrackResponse) string {
		return "album/" + t.AlbumID + "/" + t.MediaFileID
	})...), nil
}

// Forgiving album matches stand in only when the literal track search found nothing at all
func (s *Server) carSearchTracks(c *gin.Context, fuzzy *fuzzySearch, term string) ([]MusicTrackResponse, error) {
	tracks, err := s.searchTracks(c, term, carTrackLimit, true)
	if err != nil || len(tracks) > 0 {
		return tracks, err
	}
	return fuzzy.carTracks(carTrackLimit)
}

func (s *Server) carPlaylists(c *gin.Context) ([]carBrowseItem, error) {
	userID, ok := s.currentUserID(c)
	if !ok {
		return []carBrowseItem{}, nil
	}
	rows, err := s.db.Query(`
		SELECT p.id, p.name, p.cover_url
		FROM playlists p
		WHERE `+playlistShareScope.accessSQL("p", 1, false)+`
		ORDER BY `+database.SQLDialect().Fold("p.name")+`, p.id
		LIMIT `+strconv.Itoa(carTrackLimit)+`
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []carBrowseItem{}
	for rows.Next() {
		var id uuid.UUID
		var name string
		var cover *string
		if err := rows.Scan(&id, &name, &cover); err != nil {
			s.logDebug("car browse: skipped a row that failed to scan: %v", err)
			continue
		}
		items = append(items, carBrowseItem{ID: "playlist/" + id.String(), Title: name, PosterURL: cover, Browsable: true})
	}
	return items, rows.Err()
}

func (s *Server) carFavoriteItems(c *gin.Context) ([]carBrowseItem, error) {
	tracks, err := s.carFavoriteTracks(c)
	if err != nil {
		return nil, err
	}
	return carTrackItems(tracks, func(t MusicTrackResponse) string {
		return "favorites/" + t.MediaFileID
	}), nil
}

func (s *Server) carAlbumItems(c *gin.Context, kind, albumID string) ([]carBrowseItem, error) {
	id, err := uuid.Parse(albumID)
	if err != nil {
		return []carBrowseItem{}, nil
	}
	tracks, err := s.carAlbumTracks(c, id)
	if err != nil {
		return nil, err
	}
	return carTrackItems(tracks, func(t MusicTrackResponse) string {
		return kind + "/" + albumID + "/" + t.MediaFileID
	}), nil
}

func (s *Server) carPlaylistItems(c *gin.Context, playlistID string) ([]carBrowseItem, error) {
	id, err := uuid.Parse(playlistID)
	if err != nil {
		return []carBrowseItem{}, nil
	}
	tracks, err := s.carPlaylistTracks(c, id)
	if err != nil {
		return nil, err
	}
	return carTrackItems(tracks, func(t MusicTrackResponse) string {
		return "playlist/" + playlistID + "/" + t.MediaFileID
	}), nil
}

func (s *Server) carTracks(query string, args []any) ([]MusicTrackResponse, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanMusicTrackRows(rows)
}

func (s *Server) carFavoriteTracks(c *gin.Context) ([]MusicTrackResponse, error) {
	userID, ok := s.currentUserID(c)
	if !ok {
		return []MusicTrackResponse{}, nil
	}
	query := `
		SELECT ` + musicTrackColumns + `
		FROM favorite_tracks ft
		JOIN media_files mf ON mf.id = ft.media_file_id
		JOIN media m ON mf.media_id = m.id
		WHERE ft.user_id = $1 AND m.media_type = 'music' AND mf.missing_since IS NULL
	`
	args := []any{userID}
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	query += ` ORDER BY ft.added_at DESC LIMIT ` + strconv.Itoa(carTrackLimit)
	return s.carTracks(query, args)
}

func (s *Server) carAlbumTracks(c *gin.Context, albumID uuid.UUID) ([]MusicTrackResponse, error) {
	query := `
		SELECT ` + musicTrackColumns + `
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE m.id = $1 AND mf.missing_since IS NULL AND m.media_type IN ` + mediatype.AudioSQL
	args := []any{albumID}
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	query += ` ORDER BY ` + mediatype.PartOrderBy("mf") + ` LIMIT ` + strconv.Itoa(carTrackLimit)
	return s.carTracks(query, args)
}

// Sharing a playlist shares the list, not the libraries behind it, so tracks still pass the grant and kids rules
func (s *Server) carPlaylistTracks(c *gin.Context, playlistID uuid.UUID) ([]MusicTrackResponse, error) {
	userID, ok := s.currentUserID(c)
	if !ok {
		return []MusicTrackResponse{}, nil
	}
	var visible bool
	if s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM playlists p
			WHERE p.id = $1 AND `+playlistShareScope.accessSQL("p", 2, false)+`
		)
	`, playlistID, userID).Scan(&visible) != nil || !visible {
		return []MusicTrackResponse{}, nil
	}
	query := `
		SELECT ` + musicTrackColumns + `
		FROM playlist_tracks pt
		JOIN media_files mf ON mf.id = pt.media_file_id
		JOIN media m ON mf.media_id = m.id
		WHERE pt.playlist_id = $1 AND mf.missing_since IS NULL AND m.media_type IN ` + mediatype.AudioSQL
	args := []any{playlistID}
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	query += ` ORDER BY pt.position, pt.added_at LIMIT ` + strconv.Itoa(carTrackLimit)
	return s.carTracks(query, args)
}

type carResolveResponse struct {
	MediaType        string               `json:"media_type"`
	StartIndex       int                  `json:"start_index"`
	StartTimeSeconds float64              `json:"start_time_seconds"`
	Tracks           []MusicTrackResponse `json:"tracks"`
}

// Hidden targets answer an empty list, so a resolve cannot tell hidden from empty. Only audiobooks and recent carry start_time_seconds
func (s *Server) carResolve(c *gin.Context) {
	segments := strings.Split(strings.TrimSpace(c.Query("id")), "/")
	kind := segments[0]
	ids := make([]uuid.UUID, 0, len(segments)-1)
	for _, segment := range segments[1:] {
		id, err := uuid.Parse(segment)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id"})
			return
		}
		ids = append(ids, id)
	}

	res := carResolveResponse{MediaType: "music", Tracks: []MusicTrackResponse{}}
	var err error
	switch {
	case kind == "recent" && len(ids) == 0:
		err = s.carResolveRecent(c, &res)
	case kind == "search" && len(ids) == 0:
		term := strings.TrimSpace(c.Query("q"))
		res.Tracks, err = s.carSearchTracks(c, s.newFuzzySearch(c, term), term)
	case kind == "favorites" && len(ids) <= 1:
		res.Tracks, err = s.carFavoriteTracks(c)
	case kind == "playlist" && len(ids) >= 1 && len(ids) <= 2:
		res.Tracks, err = s.carPlaylistTracks(c, ids[0])
	case (kind == "album" || kind == "audiobook") && len(ids) >= 1 && len(ids) <= 2:
		err = s.carResolveAlbum(c, ids[0], len(ids) == 1, &res)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	// The trailing file id says where to start, and under favorites it is the only id
	if startAt := len(ids) - 1; startAt == 1 || (kind == "favorites" && startAt == 0) {
		res.StartIndex = carTrackIndex(res.Tracks, ids[startAt].String())
	}
	c.JSON(http.StatusOK, res)
}

// Type comes from the row, read only after tracks exist so a hidden album answers like a missing one
func (s *Server) carResolveAlbum(c *gin.Context, albumID uuid.UUID, resume bool, res *carResolveResponse) error {
	tracks, err := s.carAlbumTracks(c, albumID)
	if err != nil || len(tracks) == 0 {
		return err
	}
	res.Tracks = tracks
	var mediaType string
	if s.db.QueryRow(`SELECT media_type FROM media WHERE id = $1`, albumID).Scan(&mediaType) == nil && mediaType != "" {
		res.MediaType = mediaType
	}
	if !resume || !mediatype.IsAudiobook(res.MediaType) {
		return nil
	}
	userID, ok := s.currentUserID(c)
	if !ok {
		return nil
	}
	index, position := s.audiobookResume(userID, albumID)
	if index < len(tracks) {
		res.StartIndex, res.StartTimeSeconds = index, position
	}
	return nil
}

// Audiobooks resume at the first unfinished chapter, other albums at the track and position that was playing
func (s *Server) carResolveRecent(c *gin.Context, res *carResolveResponse) error {
	userID, ok := s.currentUserID(c)
	if !ok {
		return nil
	}
	var albumID, fileID uuid.UUID
	var position sql.NullFloat64
	err := s.db.QueryRow(`
		SELECT m.id, ps.media_file_id, `+s.resumePositionExpr("ps", "m", "mf")+`
		FROM playback_state ps
		JOIN media_files mf ON ps.media_file_id = mf.id
		JOIN media m ON mf.media_id = m.id
		WHERE ps.user_id = $1 AND ps.last_played_at IS NOT NULL AND mf.missing_since IS NULL
		  AND m.media_type IN `+mediatype.AudioSQL+` AND `+accessPredicate(c, defaultMediaCols, 1)+`
		ORDER BY ps.last_played_at DESC
		LIMIT 1
	`, userID).Scan(&albumID, &fileID, &position)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.carResolveAlbum(c, albumID, true, res); err != nil {
		return err
	}
	if !mediatype.IsAudiobook(res.MediaType) {
		res.StartIndex = carTrackIndex(res.Tracks, fileID.String())
		if position.Valid {
			res.StartTimeSeconds = position.Float64
		}
	}
	return nil
}

// Start files the list lacks fall back to the beginning instead of failing the whole play command
func carTrackIndex(tracks []MusicTrackResponse, fileID string) int {
	for i, t := range tracks {
		if t.MediaFileID == fileID {
			return i
		}
	}
	return 0
}

func carTrackItems(tracks []MusicTrackResponse, idFor func(MusicTrackResponse) string) []carBrowseItem {
	items := []carBrowseItem{}
	for _, t := range tracks {
		subtitle := t.Artist
		if subtitle == nil {
			album := t.AlbumTitle
			subtitle = &album
		}
		items = append(items, carBrowseItem{
			ID: idFor(t), Title: t.TrackTitle, Subtitle: subtitle, PosterURL: t.PosterURL, Playable: true,
		})
	}
	return items
}
