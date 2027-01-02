// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TV series, season and episode endpoints, including per-episode audio and subtitle track metadata

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) listTVSeries(c *gin.Context) {
	window := pageQuery(c, 20)
	fromClause := `
		FROM media m
		JOIN tv_series ts ON m.id = ts.media_id
	`
	selectCols := `
		SELECT m.id, m.title, m.overview, m.release_date, m.poster_url, m.backdrop_url,
		       m.media_type, m.tmdb_id, m.tvdb_id, m.rating_average, m.rating_count, m.metadata_locked,
		       m.created_at, m.updated_at, ` + squarePosterSQL + `, ts.total_seasons, ts.total_episodes
	`
	var args []any
	var conds []string
	argPos := 1
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return
	}
	if libraryID != nil {
		conds = append(conds, fmt.Sprintf("m.library_id = $%d", argPos))
		args = append(args, *libraryID)
		argPos++
	} else {
		// The global TV page lists real TV shows only, documentary series stay on the documentaries listing
		conds = append(conds, "m.media_type = 'tv_series'")
	}
	if genre := strings.TrimSpace(c.Query("genre")); genre != "" {
		conds = append(conds, fmt.Sprintf(`m.id IN (
			SELECT mg.media_id FROM media_genres mg
			WHERE mg.genre_id IN (SELECT g.id FROM genres g WHERE `+database.SQLDialect().Fold("g.name")+` = $%d)
		)`, argPos))
		args = append(args, strings.ToLower(genre))
		argPos++
	}
	if userID, hasUser := s.currentUserID(c); hasUser {
		conds = append(conds, accessPredicate(c, defaultMediaCols, argPos))
		args = append(args, userID)
		argPos++
	} else if !isAdminContext(c) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	} else {
		// Admin tokens without a user still get a catalogue without entries whose files are all gone
		conds = append(conds, strings.TrimPrefix(missingFilter(defaultMediaCols), " AND "))
	}
	if len(conds) > 0 {
		fromClause += " WHERE " + strings.Join(conds, " AND ")
	}

	// Whitelisted sort columns, mirroring getMedia in media.go
	sortBy := c.DefaultQuery("sort", "created_at")
	order := c.DefaultQuery("order", "desc")
	allowedSorts := map[string]bool{
		"title": true, "release_date": true, "rating_average": true,
		"created_at": true, "duration_minutes": true,
	}
	if !allowedSorts[sortBy] {
		sortBy = "created_at"
	}
	if order != "asc" && order != "desc" {
		order = "desc"
	}
	query := selectCols + fromClause + fmt.Sprintf(" ORDER BY %s %s, m.id", sortExpr(sortBy), strings.ToUpper(order))
	query += fmt.Sprintf(" LIMIT $%d OFFSET $%d", argPos, argPos+1)
	args = append(args, window.limit, window.offset())

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query TV series"})
		return
	}
	defer rows.Close()

	var seriesList []struct {
		models.Media
		TotalSeasons  int `json:"total_seasons"`
		TotalEpisodes int `json:"total_episodes"`
	}

	for rows.Next() {
		var item struct {
			models.Media
			TotalSeasons  int `json:"total_seasons"`
			TotalEpisodes int `json:"total_episodes"`
		}
		var releaseDate sql.NullTime
		err := rows.Scan(
			&item.ID, &item.Title, &item.Overview, &releaseDate, &item.PosterURL, &item.BackdropURL,
			&item.MediaType, &item.TMDBID, &item.TVDBID, &item.RatingAverage, &item.RatingCount, &item.MetadataLocked,
			&item.CreatedAt, &item.UpdatedAt, &item.SquarePoster, &item.TotalSeasons, &item.TotalEpisodes,
		)
		if err != nil {
			s.logDebug("tv series: skipped a row that failed to scan: %v", err)
			continue
		}
		if releaseDate.Valid {
			item.ReleaseDate = &releaseDate.Time
		}
		seriesList = append(seriesList, item)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query TV series"})
		return
	}

	var total int
	countArgs := args[:len(args)-2]
	if err := s.db.QueryRow("SELECT COUNT(*) "+fromClause, countArgs...).Scan(&total); err != nil {
		total = len(seriesList)
	}
	c.JSON(http.StatusOK, gin.H{"media": seriesList, "total": total, "page": window.page, "limit": window.limit})
}

func (s *Server) getTVSeries(c *gin.Context) {
	id := c.Param("id")
	mediaID, err := uuid.Parse(id)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid series ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	var m models.Media
	var releaseDate sql.NullTime
	var certification sql.NullString
	var certificationAge sql.NullInt32
	err = s.db.QueryRow(`
		SELECT m.id, m.library_id, m.title, m.overview, m.release_date, m.poster_url, m.backdrop_url,
		       m.media_type, m.imdb_id, m.tmdb_id, m.tvdb_id, m.rating_average, m.rating_count,
		       m.certification, m.certification_age, m.metadata_locked, m.created_at, m.updated_at, `+squarePosterSQL+`, `+newestFirstSQL+`
		FROM media m WHERE m.id = $1
	`, mediaID).Scan(
		&m.ID, &m.LibraryID, &m.Title, &m.Overview, &releaseDate, &m.PosterURL, &m.BackdropURL,
		&m.MediaType, &m.IMDBID, &m.TMDBID, &m.TVDBID, &m.RatingAverage, &m.RatingCount,
		&certification, &certificationAge, &m.MetadataLocked, &m.CreatedAt, &m.UpdatedAt, &m.SquarePoster, &m.NewestFirst,
	)

	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Series not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load series"})
		return
	}
	if releaseDate.Valid {
		m.ReleaseDate = &releaseDate.Time
	}
	if certification.Valid {
		m.Certification = &certification.String
	}
	if certificationAge.Valid {
		age := int(certificationAge.Int32)
		m.CertificationAge = &age
	}

	var series models.TVSeries
	err = s.db.QueryRow(`
		SELECT id, media_id, total_seasons, total_episodes, root_path
		FROM tv_series WHERE media_id = $1
	`, mediaID).Scan(
		&series.ID, &series.MediaID, &series.TotalSeasons, &series.TotalEpisodes, &series.RootPath,
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load series metadata"})
		return
	}

	type seasonPayload struct {
		models.TVSeason
		Episodes []models.TVEpisode `json:"episodes"`
	}

	var payload struct {
		models.Media
		Series  models.TVSeries `json:"series"`
		Seasons []seasonPayload `json:"seasons"`
	}
	payload.Media = m
	payload.Series = series
	payload.Series.RootPath = shownFolder(c, series.RootPath)
	payload.Genres = s.mediaGenres(mediaID)

	_, direction := episodeOrder(m.NewestFirst)
	seasonsRows, err := s.db.Query(`
		SELECT id, series_id, season_number, title, overview, poster_url, air_date, episode_count, created_at, folder_path
		FROM tv_seasons WHERE series_id = $1 ORDER BY season_number `+direction, series.ID)
	if err == nil {
		defer seasonsRows.Close()
		for seasonsRows.Next() {
			var season models.TVSeason
			var airDate sql.NullTime
			err := seasonsRows.Scan(
				&season.ID, &season.SeriesID, &season.SeasonNumber, &season.Title, &season.Overview,
				&season.PosterURL, &airDate, &season.EpisodeCount, &season.CreatedAt, &season.FolderPath,
			)
			if err != nil {
				continue
			}
			if airDate.Valid {
				season.AirDate = &airDate.Time
			}
			season.FolderPath = shownFolder(c, season.FolderPath)

			episodesRows, err := s.db.Query(tvEpisodesBySeasonQuery+direction, season.ID)
			seasonPayload := seasonPayload{TVSeason: season}
			if err == nil {
				for episodesRows.Next() {
					episode, err := s.scanEpisodeRow(c, episodesRows)
					if err != nil {
						continue
					}
					seasonPayload.Episodes = append(seasonPayload.Episodes, episode)
				}
				episodesRows.Close()
				_ = episodesRows.Err()
				s.attachEpisodeTracks(seasonPayload.Episodes)
			}
			payload.Seasons = append(payload.Seasons, seasonPayload)
		}
		_ = seasonsRows.Err()
	}

	c.JSON(http.StatusOK, payload)
}

const seasonHasPresentFiles = `EXISTS (
	SELECT 1 FROM tv_episodes te
	JOIN media_files mf ON mf.id = te.media_file_id
	WHERE te.season_id = ts.id AND mf.missing_since IS NULL
)`

func (s *Server) getTVSeasons(c *gin.Context) {
	id := c.Param("id")
	mediaID, err := uuid.Parse(id)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid series ID"})
		return
	}

	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	var seriesID uuid.UUID
	var newestFirst bool
	err = s.db.QueryRow(`SELECT tvs.id, `+newestFirstSQL+` FROM tv_series tvs JOIN media m ON m.id = tvs.media_id WHERE m.id = $1`, mediaID).Scan(&seriesID, &newestFirst)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Series not found"})
		return
	}

	_, direction := episodeOrder(newestFirst)
	// Seasons stay while one episode is still playable and go as a whole when none is
	rows, err := s.db.Query(`
		SELECT id, series_id, season_number, title, overview, poster_url, air_date, episode_count, created_at, folder_path
		FROM tv_seasons ts
		WHERE series_id = $1
		  AND `+seasonHasPresentFiles+`
		ORDER BY season_number `+direction, seriesID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query seasons"})
		return
	}
	defer rows.Close()

	var seasons []models.TVSeason
	for rows.Next() {
		var season models.TVSeason
		var airDate sql.NullTime
		err := rows.Scan(
			&season.ID, &season.SeriesID, &season.SeasonNumber, &season.Title, &season.Overview,
			&season.PosterURL, &airDate, &season.EpisodeCount, &season.CreatedAt, &season.FolderPath,
		)
		if err != nil {
			s.logDebug("tv seasons: skipped a row that failed to scan: %v", err)
			continue
		}
		if airDate.Valid {
			season.AirDate = &airDate.Time
		}
		season.FolderPath = shownFolder(c, season.FolderPath)
		seasons = append(seasons, season)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query seasons"})
		return
	}

	c.JSON(http.StatusOK, seasons)
}

func (s *Server) getTVEpisodes(c *gin.Context) {
	id := c.Param("id")
	seasonNumber, err := strconv.Atoi(c.Param("seasonNumber"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid season number"})
		return
	}

	mediaID, err := uuid.Parse(id)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid series ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	var seasonID uuid.UUID
	var newestFirst bool
	err = s.db.QueryRow(`
		SELECT ts.id, `+newestFirstSQL+` FROM tv_seasons ts
		JOIN tv_series tvs ON ts.series_id = tvs.id
		JOIN media m ON m.id = tvs.media_id
		WHERE tvs.media_id = $1 AND ts.season_number = $2
		  AND `+seasonHasPresentFiles+`
	`, mediaID, seasonNumber).Scan(&seasonID, &newestFirst)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Season not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query episodes"})
		return
	}

	_, direction := episodeOrder(newestFirst)
	rows, err := s.db.Query(tvEpisodesBySeasonQuery+direction, seasonID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query episodes"})
		return
	}
	defer rows.Close()

	var episodes []models.TVEpisode
	for rows.Next() {
		episode, err := s.scanEpisodeRow(c, rows)
		if err != nil {
			continue
		}
		episodes = append(episodes, episode)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query episodes"})
		return
	}
	s.attachEpisodeTracks(episodes)

	c.JSON(http.StatusOK, episodes)
}

// The caller appends the direction
const tvEpisodesBySeasonQuery = `
	SELECT te.id, te.season_id, te.episode_number, te.title, te.overview, te.still_url, te.air_date,
	       te.duration_minutes, te.file_path, te.media_file_id, mf.missing_since, te.created_at
	FROM tv_episodes te
	LEFT JOIN media_files mf ON mf.id = te.media_file_id
	WHERE te.season_id = $1 ORDER BY te.episode_number `

// Scans one row selected with tvEpisodesBySeasonQuery and resolves the file's audio and subtitle tracks
func (s *Server) scanEpisodeRow(c *gin.Context, rows *sql.Rows) (models.TVEpisode, error) {
	var episode models.TVEpisode
	var airDate sql.NullTime
	var duration sql.NullInt32
	var filePath sql.NullString
	var mediaFileID sql.NullString
	var missingSince sql.NullTime
	err := rows.Scan(
		&episode.ID, &episode.SeasonID, &episode.EpisodeNumber, &episode.Title,
		&episode.Overview, &episode.StillURL, &airDate, &duration, &filePath, &mediaFileID, &missingSince, &episode.CreatedAt,
	)
	if err != nil {
		return episode, err
	}
	if missingSince.Valid {
		episode.MissingSince = &missingSince.Time
	}
	if airDate.Valid {
		episode.AirDate = &airDate.Time
	}
	if duration.Valid {
		value := int(duration.Int32)
		episode.DurationMinutes = &value
	}
	if filePath.Valid && filePath.String != "" {
		episode.FilePath = trimmedStringPtr(shownPath(c, filePath.String))
	}
	if mediaFileID.Valid {
		if parsed, err := uuid.Parse(mediaFileID.String); err == nil {
			episode.MediaFileID = &parsed
		}
	}
	return episode, nil
}

func (s *Server) attachEpisodeTracks(episodes []models.TVEpisode) {
	fileIDs := make([]uuid.UUID, 0, len(episodes))
	for _, episode := range episodes {
		if episode.MediaFileID != nil {
			fileIDs = append(fileIDs, *episode.MediaFileID)
		}
	}
	if len(fileIDs) == 0 {
		return
	}
	audio, subs := s.loadTracksForFiles(fileIDs)
	for i := range episodes {
		if episodes[i].MediaFileID == nil {
			continue
		}
		episodes[i].AudioTracks = audio[*episodes[i].MediaFileID]
		episodes[i].SubtitleTracks = subs[*episodes[i].MediaFileID]
	}
}

func (s *Server) loadMediaTracks(mediaFileID uuid.UUID) ([]models.MediaAudioTrack, []models.MediaSubtitleTrack) {
	audio, subs := s.loadTracksForFiles([]uuid.UUID{mediaFileID})
	return audio[mediaFileID], subs[mediaFileID]
}

// Keyed by file, so a season costs two queries rather than two per episode
func (s *Server) loadTracksForFiles(
	fileIDs []uuid.UUID,
) (map[uuid.UUID][]models.MediaAudioTrack, map[uuid.UUID][]models.MediaSubtitleTrack) {
	audioByFile := map[uuid.UUID][]models.MediaAudioTrack{}
	subsByFile := map[uuid.UUID][]models.MediaSubtitleTrack{}
	if len(fileIDs) == 0 {
		return audioByFile, subsByFile
	}
	burnIn := s.currentTranscodingSettings().SubtitleBurnInEnabled()
	rows, err := s.db.Query(`
		SELECT media_file_id, track_index, language, codec, channels, bitrate, default_track, forced_track, created_at
		FROM media_audio_tracks WHERE media_file_id IN `+database.In(1, len(fileIDs))+`
		ORDER BY media_file_id, track_index
	`, database.Expand([]any{}, fileIDs)...)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var track models.MediaAudioTrack
			var language sql.NullString
			var codec sql.NullString
			var channels sql.NullString
			var bitrate sql.NullInt64
			if err := rows.Scan(
				&track.MediaFileID,
				&track.TrackIndex,
				&language,
				&codec,
				&channels,
				&bitrate,
				&track.Default,
				&track.Forced,
				&track.CreatedAt,
			); err != nil {
				s.logDebug("audio tracks: skipped a row that failed to scan: %v", err)
				continue
			}
			if language.Valid {
				track.Language = trimmedStringPtr(language.String)
			}
			if codec.Valid {
				track.Codec = trimmedStringPtr(codec.String)
			}
			if channels.Valid {
				track.Channels = trimmedStringPtr(channels.String)
			}
			if bitrate.Valid {
				value := int(bitrate.Int64)
				track.Bitrate = &value
			}
			audioByFile[track.MediaFileID] = append(audioByFile[track.MediaFileID], track)
		}
		_ = rows.Err()
	}

	rows, err = s.db.Query(`
		SELECT media_file_id, track_index, language, codec, default_track, forced_track, title, source_path IS NOT NULL, created_at
		FROM media_subtitle_tracks WHERE media_file_id IN `+database.In(1, len(fileIDs))+`
		ORDER BY media_file_id, track_index
	`, database.Expand([]any{}, fileIDs)...)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var track models.MediaSubtitleTrack
			var language sql.NullString
			var codec sql.NullString
			var title sql.NullString
			if err := rows.Scan(
				&track.MediaFileID,
				&track.TrackIndex,
				&language,
				&codec,
				&track.Default,
				&track.Forced,
				&title,
				&track.External,
				&track.CreatedAt,
			); err != nil {
				s.logDebug("subtitle tracks: skipped a row that failed to scan: %v", err)
				continue
			}
			if language.Valid {
				track.Language = trimmedStringPtr(language.String)
			}
			if codec.Valid {
				track.Codec = trimmedStringPtr(codec.String)
			}
			// Sidecars are text by definition, while an embedded stream is judged by the transcoder's rule
			track.BurnIn = burnIn && !track.External && transcode.IsBitmapSubtitle(codec.String)
			track.Playable = track.External || transcode.IsTextSubtitle(codec.String) || track.BurnIn
			if title.Valid {
				track.Title = trimmedStringPtr(title.String)
			}
			subsByFile[track.MediaFileID] = append(subsByFile[track.MediaFileID], track)
		}
		_ = rows.Err()
	}

	return audioByFile, subsByFile
}

func trimmedStringPtr(v string) *string {
	clean := strings.TrimSpace(v)
	if clean == "" {
		return nil
	}
	return &clean
}
