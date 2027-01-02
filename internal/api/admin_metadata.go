// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin metadata endpoints for editing, manual identify, provider search, artwork and ffprobe details

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type adminMediaFile struct {
	models.MediaFile
	AbsolutePath   string                      `json:"absolute_path"`
	Lyrics         lyricsState                 `json:"lyrics"`
	AudioTracks    []models.MediaAudioTrack    `json:"audio_tracks,omitempty"`
	SubtitleTracks []models.MediaSubtitleTrack `json:"subtitle_tracks,omitempty"`
}

type lyricsState struct {
	Present bool   `json:"present"`
	Timed   bool   `json:"timed"`
	Source  string `json:"source,omitempty"`
}

type adminEpisodeRow struct {
	ID            uuid.UUID       `json:"id"`
	SeasonNumber  int             `json:"season_number"`
	EpisodeNumber int             `json:"episode_number"`
	Title         *string         `json:"title"`
	Overview      *string         `json:"overview"`
	StillURL      *string         `json:"still_url"`
	AirDate       *time.Time      `json:"air_date,omitempty"`
	MediaFileID   *uuid.UUID      `json:"media_file_id"`
	File          *adminMediaFile `json:"file,omitempty"`
}

type adminSeasonRow struct {
	ID           uuid.UUID         `json:"id"`
	SeasonNumber int               `json:"season_number"`
	Title        *string           `json:"title"`
	PosterURL    *string           `json:"poster_url,omitempty"`
	Episodes     []adminEpisodeRow `json:"episodes,omitempty"`
}

// The genre_choices list is null for a type that takes any genre name
type adminMediaMetadataResponse struct {
	Media        models.Media      `json:"media"`
	Genres       []models.Genre    `json:"genres"`
	Files        []adminMediaFile  `json:"files"`
	Seasons      []adminSeasonRow  `json:"seasons,omitempty"`
	RootPath     *string           `json:"root_path,omitempty"`
	Provider     string            `json:"matched_provider,omitempty"`
	GenreChoices []string          `json:"genre_choices"`
	ProviderIDs  map[string]string `json:"provider_ids,omitempty"`
	FromPlugin   bool              `json:"from_plugin,omitempty"`
}

type adminProbeStream struct {
	Index         int     `json:"index"`
	CodecType     string  `json:"codec_type"`
	CodecName     string  `json:"codec_name"`
	Profile       string  `json:"profile,omitempty"`
	Width         int     `json:"width,omitempty"`
	Height        int     `json:"height,omitempty"`
	Channels      int     `json:"channels,omitempty"`
	ChannelLayout string  `json:"channel_layout,omitempty"`
	Language      string  `json:"language,omitempty"`
	Title         string  `json:"title,omitempty"`
	Default       bool    `json:"default"`
	Forced        bool    `json:"forced"`
	FrameRate     float64 `json:"frame_rate,omitempty"`
	BitRate       int     `json:"bitrate,omitempty"`
}

type adminProbeDetails struct {
	FormatName    string             `json:"format_name,omitempty"`
	Duration      float64            `json:"duration,omitempty"`
	FormatBitrate int                `json:"format_bitrate,omitempty"`
	VideoProfile  string             `json:"video_profile,omitempty"`
	FrameRate     float64            `json:"frame_rate,omitempty"`
	VideoBitrate  int                `json:"video_bitrate,omitempty"`
	Streams       []adminProbeStream `json:"streams,omitempty"`
}

func providerHTTPError(err error) (int, string) {
	if err == nil {
		return http.StatusOK, ""
	}
	if errors.Is(err, metadata.ErrProviderBusy) {
		return http.StatusServiceUnavailable, "The provider is busy. Try again in a minute"
	}
	msg := err.Error()
	if strings.Contains(strings.ToLower(msg), "not configured") {
		return http.StatusBadRequest, msg + ". Configure the API keys in the Metadata settings"
	}
	return http.StatusBadGateway, msg
}

func respondProviderError(c *gin.Context, err error) {
	status, msg := providerHTTPError(err)
	c.JSON(status, gin.H{"error": msg})
}

func (s *Server) assetURLFromPath(baseDir, candidate string) *string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return nil
	}
	full := candidate
	if !filepath.IsAbs(candidate) {
		full = filepath.Join(baseDir, candidate)
	}
	full = filepath.Clean(full)
	if _, err := os.Stat(full); err != nil {
		return nil
	}
	base := filepath.Clean(s.config.MediaPath)
	cacheBase := filepath.Clean(s.config.MetadataCachePath)
	if mediapath.Within(cacheBase, full) {
		encoded := url.QueryEscape(full)
		value := "/api/assets?path=" + encoded
		return &value
	}
	if !mediapath.Within(base, full) {
		return nil
	}
	relative := mediapath.Relative(s.config.MediaPath, full)
	if relative == "" {
		return nil
	}
	encoded := url.QueryEscape(relative)
	value := "/api/assets?path=" + encoded
	return &value
}

// What every writer of artwork and sidecars reads, the server settings with the library language and overrides on top
func (s *Server) metadataSettingsForLibrary(library *models.Library) models.MetadataSettings {
	base := s.currentMetadataSettings()
	if library != nil {
		if strings.TrimSpace(library.Language) != "" {
			base.ProviderLanguage = library.Language
		}
		if library.MetadataSettings != nil {
			base = mergeMetadataSettings(base, library.MetadataSettings)
		}
		// The folders of these titles hold pointers only, and no sidecar belongs beside them
		if library.PluginID != "" {
			base.WriteNFO, base.StoreMode = false, "cache"
		}
	}
	return base
}

// An unknown library id falls back to the server-wide settings
func (s *Server) metadataSettingsForLibraryID(id uuid.UUID) models.MetadataSettings {
	library, _ := s.loadLibrary(id)
	return s.metadataSettingsForLibrary(library)
}

var errEnrichmentDisabled = errors.New("TMDB enrichment disabled for library")

func metadataEnrichmentEnabled(library *models.Library, settings models.MetadataSettings) bool {
	return scanner.LibraryMetadataLookupsEnabled(library) && slices.Contains(settings.ProviderPriority, "tmdb") &&
		metadata.ProviderConfigured("tmdb", settings.Providers)
}

func (s *Server) tmdbForMedia(ctx context.Context, libraryID string) (*metadata.TMDBProvider, models.MetadataSettings, error) {
	var settings models.MetadataSettings
	if err := ctx.Err(); err != nil {
		return nil, settings, err
	}
	id, err := uuid.Parse(libraryID)
	if err != nil {
		return nil, settings, err
	}
	library, err := s.loadLibrary(id)
	if err != nil {
		return nil, settings, err
	}
	settings = s.metadataSettingsForLibrary(library)
	if !metadataEnrichmentEnabled(library, settings) {
		return nil, settings, errEnrichmentDisabled
	}
	return metadata.TMDBFor(settings).WithContext(ctx), settings, nil
}

func (s *Server) newMetadataApplyContext(ctx context.Context, settings models.MetadataSettings) metadata.ApplyContext {
	fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
	return metadata.ApplyContext{Context: ctx,
		DB:       s.db,
		AssetURL: s.assetURLFromPath,
		WriteNFO: fetcher.ShouldWriteNFO(),
		Fetcher:  fetcher,
		Settings: settings,
		CacheDir: s.config.MetadataCachePath,
	}
}

func (s *Server) getAdminMediaMetadata(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}

	var m models.Media
	var releaseDate sql.NullTime
	var tvdbID sql.NullInt32
	var albumArtist, bookSeries, certification, narrator sql.NullString
	var bookNumber sql.NullFloat64
	err = s.db.QueryRow(`
		SELECT id, library_id, title, overview, release_date, poster_url, backdrop_url,
		       media_type, imdb_id, tmdb_id, tvdb_id, rating_average, rating_count,
		       duration_minutes, metadata_locked, album_artist, book_series, book_number, narrator, certification,
		       created_at, updated_at
		FROM media WHERE id = $1
	`, mediaID).Scan(
		&m.ID, &m.LibraryID, &m.Title, &m.Overview, &releaseDate, &m.PosterURL, &m.BackdropURL,
		&m.MediaType, &m.IMDBID, &m.TMDBID, &tvdbID, &m.RatingAverage, &m.RatingCount,
		&m.DurationMinutes, &m.MetadataLocked, &albumArtist, &bookSeries, &bookNumber, &narrator, &certification,
		&m.CreatedAt, &m.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if releaseDate.Valid {
		m.ReleaseDate = &releaseDate.Time
	}
	if tvdbID.Valid {
		v := int(tvdbID.Int32)
		m.TVDBID = &v
	}
	if albumArtist.Valid && albumArtist.String != "" {
		m.AlbumArtist = &albumArtist.String
	}
	if bookSeries.Valid && bookSeries.String != "" {
		m.BookSeries = &bookSeries.String
	}
	if bookNumber.Valid {
		m.BookNumber = &bookNumber.Float64
	}
	if narrator.Valid && narrator.String != "" {
		m.Narrator = &narrator.String
	}
	if certification.Valid && certification.String != "" {
		m.Certification = &certification.String
	}

	resp := adminMediaMetadataResponse{Media: m, ProviderIDs: map[string]string{}}
	if mediatype.IsAlbum(m.MediaType) {
		if resp.ProviderIDs, err = metadata.LoadStoredAlbumIDs(s.db, mediaID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
	}
	switch {
	case m.TVDBID != nil:
		resp.Provider = "tvdb"
	case m.TMDBID != nil:
		resp.Provider = "tmdb"
	default:
		resp.Provider = metadata.StoredAlbumIDs(resp.ProviderIDs).Provider(m.MediaType)
	}

	_ = s.db.QueryRow(`SELECT `+inPluginLibrarySQL+` FROM media m WHERE m.id = $1`, mediaID).Scan(&resp.FromPlugin)
	resp.Genres = s.mediaGenres(mediaID)
	if m.MediaType == "audiobook" && m.LibraryID != nil {
		resp.GenreChoices = metadata.AudiobookGenreChoices(s.metadataSettingsForLibraryID(*m.LibraryID).ProviderLanguage)
	}

	fileRows, err := s.db.Query(`SELECT `+adminMediaFileColumns+` FROM media_files WHERE media_id = $1 ORDER BY file_path`, mediaID)
	if err != nil {
		s.logDebug("admin metadata: file query failed: %v", err)
	} else {
		defer fileRows.Close()
		for fileRows.Next() {
			resp.Files = append(resp.Files, s.scanAdminMediaFile(fileRows))
		}
		if err := fileRows.Err(); err != nil {
			s.logDebug("admin metadata: file query failed: %v", err)
		}
		s.attachAdminTracks(resp.Files)
	}

	if mediatype.IsSeries(m.MediaType) {
		var rootPath sql.NullString
		_ = s.db.QueryRow(`SELECT root_path FROM tv_series WHERE media_id = $1`, mediaID).Scan(&rootPath)
		if rootPath.Valid {
			resp.RootPath = &rootPath.String
		}
		resp.Seasons = s.loadAdminSeasons(mediaID)
	}

	c.JSON(http.StatusOK, resp)
}

func describeLyrics(text, source string) lyricsState {
	if strings.TrimSpace(text) == "" {
		return lyricsState{}
	}
	return lyricsState{Present: true, Timed: metadata.LyricsAreTimed(text), Source: source}
}

// The SELECT column list scanAdminMediaFile expects
const adminMediaFileColumns = `id, media_id, file_path, title, track_number, file_size, mime_type,
		       duration_seconds, video_codec, audio_codec, width, height, container, created_at,
		       COALESCE(lyrics, ''), COALESCE(lyrics_source, '')`

func (s *Server) scanAdminMediaFile(rows *sql.Rows) adminMediaFile {
	var f adminMediaFile
	var title sql.NullString
	var trackNum sql.NullInt32
	var videoCodec, audioCodec, container sql.NullString
	var width, height sql.NullInt32
	var lyrics, lyricsSource string
	if err := rows.Scan(
		&f.ID, &f.MediaID, &f.FilePath, &title, &trackNum, &f.FileSize, &f.MimeType,
		&f.DurationSeconds, &videoCodec, &audioCodec, &width, &height, &container, &f.CreatedAt,
		&lyrics, &lyricsSource,
	); err != nil {
		s.logDebug("admin metadata: a row failed to scan: %v", err)
	}
	f.Lyrics = describeLyrics(lyrics, lyricsSource)
	if title.Valid {
		f.Title = &title.String
	}
	if trackNum.Valid {
		v := int(trackNum.Int32)
		f.TrackNumber = &v
	}
	if videoCodec.Valid {
		f.VideoCodec = &videoCodec.String
	}
	if audioCodec.Valid {
		f.AudioCodec = &audioCodec.String
	}
	if width.Valid {
		v := int(width.Int32)
		f.Width = &v
	}
	if height.Valid {
		v := int(height.Int32)
		f.Height = &v
	}
	if container.Valid {
		f.Container = &container.String
	}
	f.AbsolutePath = mediapath.Resolve(s.config.MediaPath, f.FilePath)
	return f
}

// Fills tracks in place with one query per track table, whatever the number of files
func (s *Server) attachAdminTracks(files []adminMediaFile) {
	if len(files) == 0 {
		return
	}
	byID := make(map[uuid.UUID]int, len(files))
	ids := make([]uuid.UUID, 0, len(files))
	for i := range files {
		byID[files[i].ID] = i
		ids = append(ids, files[i].ID)
	}
	args := database.Expand([]any{}, ids)
	in := database.In(1, len(ids))

	audioRows, err := s.db.Query(`
		SELECT media_file_id, track_index, language, codec, channels, bitrate, default_track, forced_track, created_at
		FROM media_audio_tracks WHERE media_file_id IN `+in+` ORDER BY media_file_id, track_index
	`, args...)
	if err != nil {
		s.logDebug("admin metadata: audio track query failed: %v", err)
		return
	}
	defer audioRows.Close()
	for audioRows.Next() {
		var t models.MediaAudioTrack
		var lang, codec, channels sql.NullString
		var bitrate sql.NullInt64
		if err := audioRows.Scan(&t.MediaFileID, &t.TrackIndex, &lang, &codec, &channels, &bitrate, &t.Default, &t.Forced, &t.CreatedAt); err != nil {
			s.logDebug("admin metadata: an audio track failed to scan: %v", err)
			continue
		}
		if lang.Valid {
			t.Language = &lang.String
		}
		if codec.Valid {
			t.Codec = &codec.String
		}
		if channels.Valid {
			t.Channels = &channels.String
		}
		if bitrate.Valid {
			v := int(bitrate.Int64)
			t.Bitrate = &v
		}
		if i, ok := byID[t.MediaFileID]; ok {
			files[i].AudioTracks = append(files[i].AudioTracks, t)
		}
	}
	if err := audioRows.Err(); err != nil {
		s.logDebug("admin metadata: audio track query failed: %v", err)
	}

	subRows, err := s.db.Query(`
		SELECT media_file_id, track_index, language, codec, default_track, forced_track, created_at
		FROM media_subtitle_tracks WHERE media_file_id IN `+in+` ORDER BY media_file_id, track_index
	`, args...)
	if err != nil {
		s.logDebug("admin metadata: subtitle track query failed: %v", err)
		return
	}
	defer subRows.Close()
	for subRows.Next() {
		var t models.MediaSubtitleTrack
		var lang, codec sql.NullString
		if err := subRows.Scan(&t.MediaFileID, &t.TrackIndex, &lang, &codec, &t.Default, &t.Forced, &t.CreatedAt); err != nil {
			s.logDebug("admin metadata: a subtitle track failed to scan: %v", err)
			continue
		}
		if lang.Valid {
			t.Language = &lang.String
		}
		if codec.Valid {
			t.Codec = &codec.String
		}
		if i, ok := byID[t.MediaFileID]; ok {
			files[i].SubtitleTracks = append(files[i].SubtitleTracks, t)
		}
	}
	if err := subRows.Err(); err != nil {
		s.logDebug("admin metadata: subtitle track query failed: %v", err)
	}
}

func (s *Server) adminMediaFilesByID(ids []uuid.UUID) map[uuid.UUID]adminMediaFile {
	out := map[uuid.UUID]adminMediaFile{}
	if len(ids) == 0 {
		return out
	}
	rows, err := s.db.Query(`SELECT `+adminMediaFileColumns+` FROM media_files WHERE id IN `+database.In(1, len(ids)),
		database.Expand([]any{}, ids)...)
	if err != nil {
		s.logDebug("admin metadata: file query failed: %v", err)
		return out
	}
	defer rows.Close()
	var files []adminMediaFile
	for rows.Next() {
		files = append(files, s.scanAdminMediaFile(rows))
	}
	if err := rows.Err(); err != nil {
		s.logDebug("admin metadata: file query failed: %v", err)
	}
	s.attachAdminTracks(files)
	for _, f := range files {
		out[f.ID] = f
	}
	return out
}

func (s *Server) loadAdminSeasons(mediaID uuid.UUID) []adminSeasonRow {
	rows, err := s.db.Query(`
		SELECT ts.id, ts.season_number, ts.title, ts.poster_url
		FROM tv_seasons ts
		JOIN tv_series ser ON ts.series_id = ser.id
		WHERE ser.media_id = $1
		ORDER BY ts.season_number
	`, mediaID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var seasons []adminSeasonRow
	var fileIDs []uuid.UUID
	for rows.Next() {
		var season adminSeasonRow
		if err := rows.Scan(&season.ID, &season.SeasonNumber, &season.Title, &season.PosterURL); err != nil {
			s.logDebug("admin metadata: skipped a row that failed to scan: %v", err)
			continue
		}
		epRows, err := s.db.Query(`
			SELECT e.id, e.episode_number, e.title, e.overview, e.still_url, e.media_file_id
			FROM tv_episodes e WHERE e.season_id = $1 ORDER BY e.episode_number
		`, season.ID)
		if err != nil {
			s.logDebug("admin metadata: episode query failed: %v", err)
			seasons = append(seasons, season)
			continue
		}
		for epRows.Next() {
			var ep adminEpisodeRow
			ep.SeasonNumber = season.SeasonNumber
			if epRows.Scan(&ep.ID, &ep.EpisodeNumber, &ep.Title, &ep.Overview, &ep.StillURL, &ep.MediaFileID) != nil {
				continue
			}
			if ep.MediaFileID != nil {
				fileIDs = append(fileIDs, *ep.MediaFileID)
			}
			season.Episodes = append(season.Episodes, ep)
		}
		_ = epRows.Err()
		epRows.Close()
		seasons = append(seasons, season)
	}
	if rows.Err() != nil {
		return nil
	}

	files := s.adminMediaFilesByID(fileIDs)
	for i := range seasons {
		for j := range seasons[i].Episodes {
			ep := &seasons[i].Episodes[j]
			if ep.MediaFileID == nil {
				continue
			}
			if f, ok := files[*ep.MediaFileID]; ok {
				ep.File = &f
			}
		}
	}
	return seasons
}

func (s *Server) updateAdminMediaMetadata(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	var body struct {
		Title           string    `json:"title"`
		Overview        *string   `json:"overview"`
		ReleaseDate     *string   `json:"release_date"`
		DurationMinutes *int      `json:"duration_minutes"`
		RatingAverage   *float64  `json:"rating_average"`
		AlbumArtist     *string   `json:"album_artist"`
		BookSeries      *string   `json:"book_series"`
		Narrator        *string   `json:"narrator"`
		BookNumber      *float64  `json:"book_number"`
		Genres          *[]string `json:"genres"`
		Lockdata        *bool     `json:"lockdata"`
	}
	if !bindJSON(c, &body) {
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Title is required"})
		return
	}

	updates := []string{"title = $2", "updated_at = NOW()"}
	args := []any{mediaID, title}
	if body.Overview != nil {
		updates = append(updates, fmt.Sprintf("overview = $%d", len(args)+1))
		args = append(args, database.NullIfBlank(*body.Overview))
	}
	if body.ReleaseDate != nil {
		updates = append(updates, fmt.Sprintf("release_date = $%d", len(args)+1))
		args = append(args, database.NullIfBlank(*body.ReleaseDate))
	}
	if body.DurationMinutes != nil {
		updates = append(updates, fmt.Sprintf("duration_minutes = $%d", len(args)+1))
		args = append(args, *body.DurationMinutes)
	}
	if body.RatingAverage != nil {
		updates = append(updates, fmt.Sprintf("rating_average = $%d", len(args)+1))
		args = append(args, *body.RatingAverage)
	}
	if body.AlbumArtist != nil {
		updates = append(updates, fmt.Sprintf("album_artist = $%d", len(args)+1))
		args = append(args, database.NullIfBlank(*body.AlbumArtist))
	}
	if body.BookSeries != nil {
		updates = append(updates, fmt.Sprintf("book_series = $%d", len(args)+1))
		args = append(args, database.NullIfBlank(*body.BookSeries))
	}
	if body.Narrator != nil {
		updates = append(updates, fmt.Sprintf("narrator = $%d", len(args)+1))
		args = append(args, database.NullIfBlank(*body.Narrator))
	}
	if body.BookNumber != nil {
		updates = append(updates, fmt.Sprintf("book_number = $%d", len(args)+1))
		if *body.BookNumber > 0 {
			args = append(args, *body.BookNumber)
		} else {
			args = append(args, nil)
		}
	}
	if body.Lockdata != nil {
		updates = append(updates, fmt.Sprintf("metadata_locked = $%d", len(args)+1))
		args = append(args, *body.Lockdata)
	}

	if _, err := s.db.Exec(`UPDATE media SET `+strings.Join(updates, ", ")+` WHERE id = $1`, args...); err != nil {
		s.logDebug("metadata manual update failed: media=%s error=%v", mediaID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Metadata update failed"})
		return
	}

	// Locking the item or completing what a match needs resolves it for the review queue
	_, _ = s.db.Exec(`
		UPDATE media SET metadata_status = 'matched'
		WHERE id = $1 AND (metadata_locked OR `+scanner.MetadataMatchedSQL+`)
	`, mediaID)

	if body.Genres != nil {
		if err := s.replaceEditedGenres(c.Request.Context(), mediaID, *body.Genres); err != nil {
			s.logDebug("metadata manual update: genres not stored: media=%s error=%v", mediaID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Metadata update failed"})
			return
		}
	}

	s.rewriteNFOIfEnabled(mediaID, metadata.EditedNFO)

	s.logDebug("metadata manual update complete: media=%s", mediaID)
	c.JSON(http.StatusOK, gin.H{"message": "Metadata updated"})
}

// Replaces the whole list, cleaned as any other source for the type, so an audiobook keeps only curated genres
func (s *Server) replaceEditedGenres(ctx context.Context, mediaID uuid.UUID, names []string) error {
	var mediaType string
	var libraryID uuid.NullUUID
	if err := s.db.QueryRowContext(ctx, `SELECT media_type, library_id FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &libraryID); err != nil {
		return err
	}
	language := s.metadataSettingsForLibraryID(libraryID.UUID).ProviderLanguage
	cleaned := metadata.LocalizeGenres(names, language, metadata.GenreKindFor(mediaType))
	if mediaType == "music" {
		cleaned = metadata.CleanMusicGenres(names)
	}
	apply := metadata.ApplyContext{Context: ctx, DB: s.db}
	return apply.ApplyGenres(mediaID, cleaned, true)
}

func (s *Server) searchAdminMediaMetadata(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Query required"})
		return
	}
	provider := strings.ToLower(c.DefaultQuery("provider", "tmdb"))
	var year *int
	if y := c.Query("year"); y != "" {
		if parsed, err := strconv.Atoi(y); err == nil {
			year = &parsed
		}
	}

	var mediaType string
	var libraryID uuid.NullUUID
	if err := s.db.QueryRow(`SELECT media_type, library_id FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &libraryID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	isAudioSearch := mediatype.IsAlbum(mediaType)

	// Album titles are taken verbatim, since a year-like name such as "1977" is a real title
	if !isAudioSearch {
		if cleaned, parsedYear := metadata.ParseReleaseName(query); cleaned != "" {
			query = cleaned
			if year == nil {
				year = parsedYear
			}
		}
	}

	settings := s.metadataSettingsForLibraryID(libraryID.UUID)
	var results []metadata.SearchResult
	if isAudioSearch {
		artist := strings.TrimSpace(c.Query("artist"))
		album := query
		if artist == "" {
			artist, album = metadata.SplitArtistAlbum(query)
		}
		artist = metadata.NormalizeAlbumArtist(artist)
		if metadata.IsVariousArtists(artist) {
			artist = ""
		}
		results, err = metadata.NewMetadataFetcher(settings).WithContext(c.Request.Context()).AlbumProvider(provider).SearchAlbum(artist, album, year)
		if err != nil {
			respondProviderError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"results": results})
		return
	}
	if ext, ok := metadata.ExternalProviderByID(provider); ok {
		searchType := "movie"
		if mediatype.IsSeries(mediaType) {
			searchType = "tv_series"
		}
		if !ext.SupportsMediaType(searchType) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Provider does not support this media type"})
			return
		}
		results, err = ext.Search(query, year, searchType)
		if err != nil {
			respondProviderError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"results": results})
		return
	}
	switch provider {
	case "tvdb":
		tvdb := metadata.NewTVDBProvider(settings.Providers.TVDBAPIKey, settings.Providers.TVDBPin, settings.ProviderLanguage)
		if mediatype.IsSeries(mediaType) {
			results, err = tvdb.SearchTV(query, year)
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "TVDB only supports TV series"})
			return
		}
	case "omdb":
		omdb := metadata.NewOMDbProvider(settings.Providers.OMDbAPIKey)
		if mediatype.IsSeries(mediaType) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "OMDb only supports movies"})
			return
		}
		results, err = omdb.SearchMovie(query, year)
	default:
		tmdb := metadata.TMDBFor(settings)
		if mediatype.IsSeries(mediaType) {
			results, err = tmdb.SearchTV(query, year)
		} else {
			results, err = tmdb.SearchMovie(query, year)
		}
	}
	if err != nil {
		respondProviderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

// No sidecar merge, the file on disk holds the very match being corrected
func (s *Server) identifiedTVDetails(provider, externalID string, settings models.MetadataSettings) (*metadata.TVDetails, error) {
	if ext, ok := metadata.ExternalProviderByID(provider); ok {
		return ext.TVDetails(externalID)
	}
	if provider == "tvdb" {
		tvdb := metadata.NewTVDBProvider(settings.Providers.TVDBAPIKey, settings.Providers.TVDBPin, settings.ProviderLanguage)
		return tvdb.GetTVDetails(externalID)
	}
	return metadata.TMDBFor(settings).GetTVDetails(externalID)
}

func (s *Server) identifiedMovieDetails(provider, externalID string, settings models.MetadataSettings) (*metadata.MovieDetails, error) {
	if ext, ok := metadata.ExternalProviderByID(provider); ok {
		return ext.MovieDetails(externalID)
	}
	if provider == "omdb" {
		return metadata.NewOMDbProvider(settings.Providers.OMDbAPIKey).GetMovieDetails(externalID)
	}
	return metadata.TMDBFor(settings).GetMovieDetails(externalID)
}

func (s *Server) identifyAdminMedia(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	var body struct {
		Provider   string `json:"provider"`
		ExternalID string `json:"external_id"`
		Lockdata   *bool  `json:"lockdata"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ExternalID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Provider and external_id required"})
		return
	}
	provider := strings.ToLower(body.Provider)
	if provider == "" {
		provider = "tmdb"
	}

	var m models.Media
	if err := s.db.QueryRow(`SELECT id, library_id, media_type FROM media WHERE id = $1`, mediaID).
		Scan(&m.ID, &m.LibraryID, &m.MediaType); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if m.LibraryID == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Media has no library"})
		return
	}
	library, err := s.loadLibrary(*m.LibraryID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Library not found"})
		return
	}
	if library.PluginID != "" {
		c.JSON(http.StatusConflict, gin.H{"error": "A plugin fills this library, so its titles cannot be matched"})
		return
	}
	settings := s.metadataSettingsForLibrary(library)
	ctx := s.newMetadataApplyContext(c.Request.Context(), settings)
	ctx.NewIdentity = true
	ctx.ExplicitArtwork = true

	mediaPath := s.primaryMediaPath(mediaID, m.MediaType)
	if mediaPath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No media file path found"})
		return
	}

	s.logDebug("metadata identify start: media=%s provider=%s external_id=%s", mediaID, provider, body.ExternalID)
	fetcher := metadata.NewMetadataFetcher(settings)
	switch {
	case mediatype.IsAlbum(m.MediaType):
		album, err := fetcher.WithContext(c.Request.Context()).AlbumProvider(provider).GetAlbumDetails(body.ExternalID)
		if err != nil {
			respondProviderError(c, err)
			return
		}
		fetcher.FillAlbumBackdrop(album, metadata.AlbumQuery{Kind: m.MediaType})
		err = ctx.ApplyAlbumDetails(mediaID, mediaPath, album, provider, true)
		if err != nil {
			s.logDebug("metadata identify failed: media=%s provider=%s error=%v", mediaID, provider, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	case mediatype.IsSeries(m.MediaType):
		details, err := s.identifiedTVDetails(provider, body.ExternalID, settings)
		if err != nil {
			respondProviderError(c, err)
			return
		}
		fetcher.OverlayRating(details.IMDBID, &details.Rating, &details.RatingVotes)
		if err := ctx.ApplyTVDetails(mediaID, mediaPath, details, provider); err != nil {
			s.logDebug("metadata identify failed: media=%s provider=%s error=%v", mediaID, provider, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		ctx.ApplyLocalArtwork(mediaID, mediaPath, metadata.DiscoverArtwork(mediaPath))
	default:
		if provider == "tvdb" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "TVDB does not support movies"})
			return
		}
		details, err := s.identifiedMovieDetails(provider, body.ExternalID, settings)
		if err != nil {
			respondProviderError(c, err)
			return
		}
		fetcher.OverlayRating(details.IMDBID, &details.Rating, &details.RatingVotes)
		if err := ctx.ApplyMovieDetails(mediaID, mediaPath, details, provider); err != nil {
			s.logDebug("metadata identify failed: media=%s provider=%s error=%v", mediaID, provider, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		ctx.ApplyLocalArtwork(mediaID, filepath.Dir(mediaPath), metadata.DiscoverArtwork(filepath.Dir(mediaPath)))
	}
	if body.Lockdata != nil {
		_, _ = s.db.Exec(`UPDATE media SET metadata_locked = $2, updated_at = NOW() WHERE id = $1`, mediaID, *body.Lockdata)
	}
	// Resolves the item for the review queue, as 'partial' while poster or overview is missing
	s.jobs.MarkMetadataAttempt(mediaID, nil)
	if err := s.enrichMatchedMedia(c.Request.Context(), mediaID); err != nil {
		s.logDebug("metadata identify enrichment: media=%s error=%v", mediaID, err)
	}
	if mediatype.IsSeries(m.MediaType) {
		if warning := s.enqueueSeriesEpisodeRefresh(*m.LibraryID, mediaID); warning != "" {
			ctx.Warnings = append(ctx.Warnings, warning)
		}
	}
	for _, warning := range ctx.Warnings {
		s.logDebug("metadata identify warning: media=%s provider=%s warning=%s", mediaID, provider, warning)
	}
	c.JSON(http.StatusOK, gin.H{
		"message":  "metadata updated",
		"warnings": ctx.Warnings,
	})
}

// Returns a user-facing warning instead of failing the identify
func (s *Server) enqueueSeriesEpisodeRefresh(libraryID, mediaID uuid.UUID) string {
	var tmdbID sql.NullInt64
	if err := s.db.QueryRow(`SELECT tmdb_id FROM media WHERE id = $1`, mediaID).Scan(&tmdbID); err != nil || !tmdbID.Valid {
		return "episodes were not refreshed: episode metadata requires a TMDB match"
	}
	payload, _ := json.Marshal(map[string]string{"media_id": mediaID.String()})
	jobID := uuid.New()
	result, err := s.db.Exec(`
		INSERT INTO library_jobs (id, library_id, job_type, status, payload)
		SELECT $1, $2, 'series_episode_refresh', 'pending', $3
		WHERE NOT EXISTS (
			SELECT 1 FROM library_jobs
			WHERE library_id = $2 AND job_type = 'series_episode_refresh' AND status IN ('pending', 'running')
			  AND payload ->> 'media_id' = $4
		)
	`, jobID, libraryID, payload, mediaID.String())
	if err != nil {
		logbuffer.Logf("error", "backend", "failed to enqueue series_episode_refresh for media %s: %v", mediaID, err)
		return "episodes were not refreshed: failed to queue the episode refresh job"
	}
	if affected, err := result.RowsAffected(); err == nil && affected > 0 {
		s.broadcastJobByID(jobID)
	}
	return ""
}

func (s *Server) primaryMediaPath(mediaID uuid.UUID, mediaType string) string {
	if mediatype.IsSeries(mediaType) {
		var rootPath sql.NullString
		if s.db.QueryRow(`SELECT root_path FROM tv_series WHERE media_id = $1`, mediaID).Scan(&rootPath) == nil && rootPath.Valid {
			return mediapath.Resolve(s.config.MediaPath, rootPath.String)
		}
	}
	var filePath string
	if err := s.db.QueryRow(`SELECT file_path FROM media_files mf WHERE mf.media_id = $1 ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1`, mediaID).Scan(&filePath); err != nil {
		return ""
	}
	return mediapath.Resolve(s.config.MediaPath, filePath)
}

func (s *Server) getAdminMediaImages(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	imageType := c.DefaultQuery("type", "poster")

	var mediaType string
	var tmdbID sql.NullInt32
	var libraryID uuid.NullUUID
	if err := s.db.QueryRow(`SELECT media_type, tmdb_id, library_id FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &tmdbID, &libraryID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	settings := s.metadataSettingsForLibraryID(libraryID.UUID)
	set := s.localImageSet(mediaID, mediaType)
	if mediatype.IsAlbum(mediaType) {
		if err := s.addAlbumImages(c.Request.Context(), &set, mediaID, settings); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
		respondImageSet(c, set, imageType)
		return
	}
	if !tmdbID.Valid {
		if len(set.Posters) == 0 && len(set.Backdrops) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Identify the item first, image browsing needs a TMDB id"})
			return
		}
		respondImageSet(c, set, imageType)
		return
	}

	tmdb := metadata.TMDBFor(settings)
	id := strconv.Itoa(int(tmdbID.Int32))
	var provided *metadata.ImageSet
	if mediatype.IsSeries(mediaType) {
		provided, err = tmdb.GetTVImages(id)
	} else {
		provided, err = tmdb.GetMovieImages(id)
	}
	if err != nil {
		respondProviderError(c, err)
		return
	}
	set.Posters = append(set.Posters, provided.Posters...)
	set.Backdrops = append(set.Backdrops, provided.Backdrops...)
	respondImageSet(c, set, imageType)
}

func respondImageSet(c *gin.Context, set metadata.ImageSet, imageType string) {
	switch imageType {
	case "backdrop":
		c.JSON(http.StatusOK, gin.H{"images": set.Backdrops})
	case "all":
		c.JSON(http.StatusOK, set)
	default:
		c.JSON(http.StatusOK, gin.H{"images": set.Posters})
	}
}

// The artwork files in the item's own folders come first, so an admin can always go back to one
func (s *Server) localImageSet(mediaID uuid.UUID, mediaType string) metadata.ImageSet {
	set := metadata.ImageSet{Posters: []metadata.ImageCandidate{}, Backdrops: []metadata.ImageCandidate{}}
	mediaPath := s.primaryMediaPath(mediaID, mediaType)
	if mediaPath == "" {
		return set
	}
	dirs := []string{filepath.Dir(mediaPath)}
	switch {
	case mediatype.IsSeries(mediaType):
		dirs = []string{mediaPath}
	case mediatype.IsAlbum(mediaType):
		if albumDir := metadata.AlbumDirForTrack(mediaPath); albumDir != dirs[0] {
			dirs = append(dirs, albumDir)
		}
	}
	for _, dir := range dirs {
		for _, file := range metadata.LocalArtworkFiles(dir, "poster") {
			if url := s.assetURLFromPath(dir, file); url != nil {
				set.Posters = append(set.Posters, metadata.ImageCandidate{URL: *url, Source: "local"})
			}
		}
		for _, file := range metadata.LocalArtworkFiles(dir, "backdrop") {
			if url := s.assetURLFromPath(dir, file); url != nil {
				set.Backdrops = append(set.Backdrops, metadata.ImageCandidate{URL: *url, Source: "local"})
			}
		}
	}
	return set
}

// Albums carry no TMDB id, so the provider candidates are the stored catalog covers plus artist fanart
func (s *Server) addAlbumImages(ctx context.Context, set *metadata.ImageSet, mediaID uuid.UUID, settings models.MetadataSettings) error {
	var mediaType, artist string
	if err := s.db.QueryRowContext(ctx, `SELECT media_type, COALESCE(album_artist, '') FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &artist); err != nil {
		return err
	}
	stored, err := metadata.LoadStoredAlbumIDs(s.db, mediaID)
	if err != nil {
		return err
	}
	fetcher := metadata.NewMetadataFetcher(settings).WithContext(ctx)
	for _, provider := range metadata.AlbumProvidersForKind(mediaType) {
		id := stored[provider]
		if id == "" {
			continue
		}
		if details, err := fetcher.AlbumProvider(provider).GetAlbumDetails(id); err == nil && details.PosterURL != nil && *details.PosterURL != "" {
			set.Posters = append(set.Posters, metadata.ImageCandidate{URL: *details.PosterURL})
		}
	}
	if mediaType == "music" && artist != "" {
		if details, _ := fetcher.ArtistDetails(artist); details != nil && details.Fanart != nil {
			set.Backdrops = append(set.Backdrops, metadata.ImageCandidate{URL: *details.Fanart})
		}
	}
	return nil
}

func (s *Server) applyAdminMediaImage(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	var body struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ImageURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Type and image_url required"})
		return
	}

	var m models.Media
	if err := s.db.QueryRow(`SELECT id, library_id, media_type, title FROM media WHERE id = $1`, mediaID).
		Scan(&m.ID, &m.LibraryID, &m.MediaType, &m.Title); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}
	if m.LibraryID == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Media has no library"})
		return
	}
	settings := s.metadataSettingsForLibraryID(*m.LibraryID)
	ctx := s.newMetadataApplyContext(c.Request.Context(), settings)
	ctx.ExplicitArtwork = true
	mediaPath := s.primaryMediaPath(mediaID, m.MediaType)
	if mediaPath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Media has no file path"})
		return
	}
	imageKey := mediaPath
	if mediatype.IsSeries(m.MediaType) {
		imageKey = filepath.Join(mediaPath, "tvshow.nfo")
	}
	mediaDir := filepath.Dir(imageKey)
	url := body.ImageURL
	var art metadata.ArtworkPaths
	if body.Type != "poster" && body.Type != "backdrop" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Type must be poster or backdrop"})
		return
	}

	switch {
	case !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://"):
		// Local files are used where they lie, so the pick never copies or changes the media folder
		local, assetURL, ok := s.localArtworkAsset(url)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "image_url must be an http or https URL or an artwork file in the media folder"})
			return
		}
		err = metadata.SetMediaArtwork(c.Request.Context(), s.db, mediaID, body.Type, assetURL, true)
		if body.Type == "poster" {
			art.PosterPath = local
		} else {
			art.BackdropPath = local
		}
	case body.Type == "backdrop":
		art.BackdropPath, err = ctx.DownloadAndSetBackdrop(mediaID, mediaDir, imageKey, &url)
	default:
		art.PosterPath, err = ctx.DownloadAndSetPoster(mediaID, mediaDir, imageKey, &url)
	}
	if err != nil {
		s.logDebug("metadata image apply failed: media=%s type=%s path=%s error=%v", mediaID, body.Type, mediaPath, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if ctx.WriteNFO {
		if err := s.rewriteNFOFromDB(mediaID, m.MediaType, mediaPath, art, metadata.FillNFO); err != nil {
			ctx.AddWarning("Could not save the NFO file: %v", err)
		}
	}
	for _, warning := range ctx.Warnings {
		s.logDebug("metadata image apply warning: media=%s type=%s warning=%s", mediaID, body.Type, warning)
	}
	c.JSON(http.StatusOK, gin.H{"message": "Image updated", "warnings": ctx.Warnings})
}

// The file behind an /api/assets URL when it is an artwork file inside the media root, with the URL in its stored form
func (s *Server) localArtworkAsset(assetURL string) (string, string, bool) {
	path := metadata.AssetPathFromURL(assetURL)
	if path == "" || !isArtworkFile(path) {
		return "", "", false
	}
	base := filepath.Clean(s.config.MediaPath)
	full := filepath.Clean(path)
	if !filepath.IsAbs(full) {
		full = filepath.Join(base, full)
	}
	if !mediapath.Within(base, full) {
		return "", "", false
	}
	if info, err := os.Stat(full); err != nil || info.IsDir() {
		return "", "", false
	}
	stored := s.assetURLFromPath(filepath.Dir(full), full)
	if stored == nil {
		return "", "", false
	}
	return full, *stored, true
}

// Unlinks only our own artwork, the cache or "*.poster.jpg" sidecars, never a user file like "poster.jpg"
func (s *Server) removeAdminMediaImage(c *gin.Context) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	imageType := c.DefaultQuery("type", "poster")
	if imageType != "poster" && imageType != "backdrop" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Type must be poster or backdrop"})
		return
	}

	var m models.Media
	if err := s.db.QueryRow(`SELECT id, library_id, media_type, title FROM media WHERE id = $1`, mediaID).
		Scan(&m.ID, &m.LibraryID, &m.MediaType, &m.Title); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	}

	// The removed image goes back to the automatic rules, so the next scan or refresh may fill it again
	if err := metadata.ClearMediaArtwork(c.Request.Context(), s.db, mediaID, imageType); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove image"})
		return
	}

	var warnings []string
	if m.LibraryID != nil {
		settings := s.metadataSettingsForLibraryID(*m.LibraryID)
		mediaPath := s.primaryMediaPath(mediaID, m.MediaType)
		if mediaPath != "" {
			imageKey := mediaPath
			if mediatype.IsSeries(m.MediaType) {
				imageKey = filepath.Join(mediaPath, "tvshow.nfo")
			}
			base := metadata.GetImagePath(imageKey, imageType, settings.StoreMode, s.config.MetadataCachePath)
			cacheBase := filepath.Clean(s.config.MetadataCachePath)
			// Artwork is stored under the extension its bytes call for, so every extension has to go
			for _, ext := range metadata.ImageExtensions {
				imagePath := metadata.ImagePathWithExt(base, ext)
				ownSidecar := strings.HasSuffix(imagePath, "."+imageType+ext)
				if mediapath.Within(cacheBase, filepath.Clean(imagePath)) || ownSidecar {
					_ = os.Remove(imagePath)
				}
			}
			if settings.WriteNFO {
				if err := s.rewriteNFOFromDB(mediaID, m.MediaType, mediaPath, metadata.ArtworkPaths{
					ClearPoster: imageType == "poster", ClearBackdrop: imageType == "backdrop",
				}, metadata.FillNFO); err != nil {
					warning := fsdiag.WriteError("save the NFO file", mediaPath, err)
					warnings = append(warnings, warning)
					logbuffer.Log("warn", "backend", warning)
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "Image removed", "warnings": warnings})
}

// mode says how far the row overrules the sidecar, as metadata.NFOWriteMode describes
func (s *Server) rewriteNFOIfEnabled(mediaID uuid.UUID, mode metadata.NFOWriteMode) {
	var mediaType string
	var libraryID uuid.NullUUID
	if err := s.db.QueryRow(`SELECT media_type, library_id FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &libraryID); err != nil || !libraryID.Valid {
		return
	}
	library, err := s.loadLibrary(libraryID.UUID)
	if err != nil || !s.metadataSettingsForLibrary(library).WriteNFO {
		return
	}
	if mediaPath := s.primaryMediaPath(mediaID, mediaType); mediaPath != "" {
		if err := s.rewriteNFOFromDB(mediaID, mediaType, mediaPath, metadata.ArtworkPaths{}, mode); err != nil {
			logbuffer.Log("warn", "backend", fsdiag.WriteError("save the NFO file", mediaPath, err))
		}
	}
}

func (s *Server) rewriteNFOFromDB(mediaID uuid.UUID, mediaType, mediaPath string, art metadata.ArtworkPaths, mode metadata.NFOWriteMode) error {
	if mediatype.IsAlbum(mediaType) {
		return metadata.WriteAlbumNFOFromDB(s.bgCtx(), s.db, mediaID, mediaPath, art, mode)
	}
	return metadata.WriteTitleNFOFromDB(s.bgCtx(), s.db, mediaID, mediaPath, art, mode)
}

// Writes the 400 response itself on a bad id
func mediaAndEpisodeIDs(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
	mediaID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return uuid.Nil, uuid.Nil, false
	}
	episodeID, err := uuid.Parse(c.Param("episodeId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid episode id"})
		return uuid.Nil, uuid.Nil, false
	}
	return mediaID, episodeID, true
}

func (s *Server) getAdminEpisodeMetadata(c *gin.Context) {
	episodeID, err := uuid.Parse(c.Param("episodeId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid episode id"})
		return
	}
	var ep adminEpisodeRow
	var seasonNumber int
	var seriesMediaID uuid.UUID
	var airDate sql.NullTime
	err = s.db.QueryRow(`
		SELECT e.id, s.season_number, e.episode_number, e.title, e.overview, e.still_url, e.air_date, e.media_file_id, ser.media_id
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		WHERE e.id = $1
	`, episodeID).Scan(&ep.ID, &seasonNumber, &ep.EpisodeNumber, &ep.Title, &ep.Overview, &ep.StillURL, &airDate, &ep.MediaFileID, &seriesMediaID)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Episode not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	ep.SeasonNumber = seasonNumber
	if airDate.Valid {
		ep.AirDate = &airDate.Time
	}
	if ep.MediaFileID != nil {
		if f, ok := s.adminMediaFilesByID([]uuid.UUID{*ep.MediaFileID})[*ep.MediaFileID]; ok {
			ep.File = &f
		}
	}
	c.JSON(http.StatusOK, gin.H{"episode": ep, "series_media_id": seriesMediaID})
}

func (s *Server) identifyAdminEpisode(c *gin.Context) {
	mediaID, episodeID, ok := mediaAndEpisodeIDs(c)
	if !ok {
		return
	}

	var tmdbID sql.NullInt32
	var libraryID uuid.UUID
	if err := s.db.QueryRow(`SELECT m.tmdb_id, m.library_id FROM media m WHERE m.id = $1`, mediaID).Scan(&tmdbID, &libraryID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Series not found"})
		return
	}
	if !tmdbID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Series must be identified with TMDB first"})
		return
	}

	var seasonNumber, episodeNumber int
	var filePath sql.NullString
	err := s.db.QueryRow(`
		SELECT s.season_number, e.episode_number, mf.file_path
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		LEFT JOIN media_files mf ON e.media_file_id = mf.id
		WHERE e.id = $1 AND ser.media_id = $2
	`, episodeID, mediaID).Scan(&seasonNumber, &episodeNumber, &filePath)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Episode not found"})
		return
	}

	settings := s.metadataSettingsForLibraryID(libraryID)
	ctx := s.newMetadataApplyContext(c.Request.Context(), settings)

	tmdb := metadata.TMDBFor(settings)
	details, err := tmdb.GetTVEpisodeDetails(strconv.Itoa(int(tmdbID.Int32)), seasonNumber, episodeNumber)
	if err != nil {
		respondProviderError(c, err)
		return
	}

	absPath := ""
	if filePath.Valid {
		absPath = mediapath.Resolve(s.config.MediaPath, filePath.String)
	}
	if absPath == "" {
		absPath = fmt.Sprintf("episode-%d", episodeNumber)
	}
	if err := ctx.ApplyEpisodeDetails(episodeID, absPath, details, metadata.ReplaceEpisodeDetails); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Episode metadata updated"})
}

func (s *Server) updateAdminEpisodeMetadata(c *gin.Context) {
	mediaID, episodeID, ok := mediaAndEpisodeIDs(c)
	if !ok {
		return
	}
	var body struct {
		Title    string  `json:"title"`
		Overview *string `json:"overview"`
		AirDate  *string `json:"air_date"`
	}
	if !bindJSON(c, &body) {
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Title is required"})
		return
	}

	var known bool
	err := s.db.QueryRow(`
		SELECT TRUE
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		WHERE e.id = $1 AND ser.media_id = $2
	`, episodeID, mediaID).Scan(&known)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Episode not found"})
		return
	}

	var airDate any
	if body.AirDate != nil && strings.TrimSpace(*body.AirDate) != "" {
		t, perr := time.Parse("2006-01-02", strings.TrimSpace(*body.AirDate))
		if perr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid air date"})
			return
		}
		airDate = t
	}
	var overview any
	if body.Overview != nil {
		overview = database.NullIfBlank(*body.Overview)
	}

	if _, err := s.db.Exec(`
		UPDATE tv_episodes
		SET title = $2,
		    overview = CASE WHEN $4 = TRUE THEN $3 ELSE overview END,
		    air_date = CASE WHEN $6 = TRUE THEN $5 ELSE air_date END,
		    updated_at = NOW()
		WHERE id = $1
	`, episodeID, title, overview, body.Overview != nil, airDate, body.AirDate != nil); err != nil {
		s.logDebug("episode manual update failed: episode=%s error=%v", episodeID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Episode update failed"})
		return
	}

	s.writeEpisodeNFOFromDB(episodeID, metadata.EditedNFO)

	var ep adminEpisodeRow
	var epAir sql.NullTime
	if err := s.db.QueryRow(`
		SELECT e.id, s.season_number, e.episode_number, e.title, e.overview, e.still_url, e.air_date, e.media_file_id
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		WHERE e.id = $1
	`, episodeID).Scan(&ep.ID, &ep.SeasonNumber, &ep.EpisodeNumber, &ep.Title, &ep.Overview, &ep.StillURL, &epAir, &ep.MediaFileID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not reload episode"})
		return
	}
	if epAir.Valid {
		ep.AirDate = &epAir.Time
	}
	c.JSON(http.StatusOK, gin.H{"episode": ep})
}

// Gated on the library's WriteNFO setting, failures are logged and not returned
func (s *Server) writeEpisodeNFOFromDB(episodeID uuid.UUID, mode metadata.NFOWriteMode) {
	var filePath sql.NullString
	var libraryID uuid.NullUUID
	if err := s.db.QueryRow(`
		SELECT mf.file_path, m.library_id
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		JOIN media m ON ser.media_id = m.id
		LEFT JOIN media_files mf ON e.media_file_id = mf.id
		WHERE e.id = $1
	`, episodeID).Scan(&filePath, &libraryID); err != nil || !libraryID.Valid || !filePath.Valid {
		return
	}
	library, err := s.loadLibrary(libraryID.UUID)
	if err != nil || !s.metadataSettingsForLibrary(library).WriteNFO {
		return
	}
	absPath := mediapath.Resolve(s.config.MediaPath, filePath.String)
	if absPath == "" {
		return
	}
	if err := metadata.WriteEpisodeNFOFromDB(s.bgCtx(), s.db, episodeID, absPath, "", nil, mode); err != nil {
		logbuffer.Log("warn", "backend", fsdiag.WriteError("refresh episode NFO", absPath, err))
	}
}

func (s *Server) getAdminEpisodeImages(c *gin.Context) {
	mediaID, episodeID, ok := mediaAndEpisodeIDs(c)
	if !ok {
		return
	}

	var tmdbID sql.NullInt32
	var libraryID uuid.NullUUID
	if err := s.db.QueryRow(`SELECT tmdb_id, library_id FROM media WHERE id = $1`, mediaID).Scan(&tmdbID, &libraryID); err != nil || !tmdbID.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Series TMDB id required"})
		return
	}
	var seasonNumber, episodeNumber int
	if err := s.db.QueryRow(`
		SELECT s.season_number, e.episode_number
		FROM tv_episodes e JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		WHERE e.id = $1 AND ser.media_id = $2
	`, episodeID, mediaID).Scan(&seasonNumber, &episodeNumber); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Episode not found"})
		return
	}

	settings := s.metadataSettingsForLibraryID(libraryID.UUID)
	tmdb := metadata.TMDBFor(settings)
	set, err := tmdb.GetTVEpisodeImages(strconv.Itoa(int(tmdbID.Int32)), seasonNumber, episodeNumber)
	if err != nil {
		respondProviderError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"images": set.Stills})
}

func (s *Server) applyAdminEpisodeImage(c *gin.Context) {
	mediaID, episodeID, ok := mediaAndEpisodeIDs(c)
	if !ok {
		return
	}
	var body struct {
		ImageURL string `json:"image_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ImageURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "image_url required"})
		return
	}

	var libraryID uuid.UUID
	var seasonNumber, episodeNumber int
	var filePath sql.NullString
	if err := s.db.QueryRow(`
		SELECT m.library_id, s.season_number, e.episode_number, mf.file_path
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		JOIN media m ON ser.media_id = m.id
		LEFT JOIN media_files mf ON e.media_file_id = mf.id
		WHERE e.id = $1 AND ser.media_id = $2
	`, episodeID, mediaID).Scan(&libraryID, &seasonNumber, &episodeNumber, &filePath); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Episode not found"})
		return
	}

	settings := s.metadataSettingsForLibraryID(libraryID)
	ctx := s.newMetadataApplyContext(c.Request.Context(), settings)

	absPath := mediapath.Resolve(s.config.MediaPath, filePath.String)
	// The name stays empty so the stored episode title survives, a placeholder would overwrite it
	details := &metadata.EpisodeDetails{
		SeasonNumber:  seasonNumber,
		EpisodeNumber: episodeNumber,
		StillURL:      &body.ImageURL,
	}
	if err := ctx.ApplyEpisodeDetails(episodeID, absPath, details, metadata.ReplaceEpisodeDetails); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Episode image updated"})
}

func (s *Server) getAdminMediaFileProbe(c *gin.Context) {
	fileID, err := uuid.Parse(c.Param("fileId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid file id"})
		return
	}

	var filePath string
	if err := s.db.QueryRow(`SELECT file_path FROM media_files WHERE id = $1`, fileID).Scan(&filePath); err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	absPath := mediapath.Resolve(s.config.MediaPath, filePath)
	if absPath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "File path not found"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()

	info, err := transcode.Probe(ctx, transcode.FFprobeBin, absPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	details := adminProbeDetails{
		FormatName:    info.FormatName,
		Duration:      info.Duration,
		FormatBitrate: info.BitRate,
	}
	if v := info.PrimaryVideo(); v != nil {
		details.VideoProfile = v.Profile
		details.FrameRate = v.FrameRate
		details.VideoBitrate = v.BitRate
	}
	for _, st := range info.Streams {
		details.Streams = append(details.Streams, adminProbeStream{
			Index:         st.Index,
			CodecType:     st.CodecType,
			CodecName:     st.CodecName,
			Profile:       st.Profile,
			Width:         st.Width,
			Height:        st.Height,
			Channels:      st.Channels,
			ChannelLayout: st.ChannelLayout,
			Language:      st.Language,
			Title:         st.Title,
			Default:       st.Default,
			Forced:        st.Forced,
			FrameRate:     st.FrameRate,
			BitRate:       st.BitRate,
		})
	}
	c.JSON(http.StatusOK, details)
}
