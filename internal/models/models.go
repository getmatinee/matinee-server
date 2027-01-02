// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package models holds the shared database-backed types the API serves
package models

import (
	"time"

	"github.com/google/uuid"
)

const ActiveStreamsWindow = "25 seconds"

type User struct {
	ID                        uuid.UUID `json:"id"`
	Username                  string    `json:"username"`
	Email                     string    `json:"email"`
	IsAdmin                   bool      `json:"is_admin"`
	FirstName                 *string   `json:"first_name,omitempty"`
	LastName                  *string   `json:"last_name,omitempty"`
	UILanguage                string    `json:"ui_language,omitempty"`
	UITheme                   string    `json:"ui_theme,omitempty"`
	PreferredAudioLanguage    *string   `json:"preferred_audio_language,omitempty"`
	PreferredSubtitleLanguage *string   `json:"preferred_subtitle_language,omitempty"`
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

type Media struct {
	ID               uuid.UUID  `json:"id"`
	LibraryID        *uuid.UUID `json:"library_id"`
	Title            string     `json:"title"`
	Overview         *string    `json:"overview"`
	ReleaseDate      *time.Time `json:"release_date"`
	PosterURL        *string    `json:"poster_url"`
	BackdropURL      *string    `json:"backdrop_url"`
	MediaType        string     `json:"media_type"`
	AlbumArtist      *string    `json:"album_artist,omitempty"`
	BookSeries       *string    `json:"book_series,omitempty"`
	BookNumber       *float64   `json:"book_number,omitempty"`
	Narrator         *string    `json:"narrator,omitempty"`
	IMDBID           *string    `json:"imdb_id"`
	TMDBID           *int       `json:"tmdb_id"`
	TVDBID           *int       `json:"tvdb_id,omitempty"`
	RatingAverage    *float64   `json:"rating_average"`
	RatingCount      int        `json:"rating_count"`
	DurationMinutes  *int       `json:"duration_minutes"`
	Certification    *string    `json:"certification,omitempty"`
	CertificationAge *int       `json:"certification_age,omitempty"`
	MetadataLocked   bool       `json:"metadata_locked"`
	SquarePoster     bool       `json:"square_poster,omitempty"`
	NewestFirst      bool       `json:"newest_first,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`

	Genres []Genre     `json:"genres,omitempty"`
	Files  []MediaFile `json:"files,omitempty"`
}

// PluginID is set when a plugin fills the library, which then has no paths of its own. PluginActive is false once that plugin let go of it
type Library struct {
	ID               uuid.UUID                `json:"id"`
	Name             string                   `json:"name"`
	LibraryType      string                   `json:"library_type"`
	Language         string                   `json:"language"`
	Scanner          string                   `json:"scanner"`
	AdvancedSettings map[string]any           `json:"advanced_settings"`
	MetadataSettings *MetadataLibrarySettings `json:"metadata_settings,omitempty"`
	Paths            []LibraryPath            `json:"paths"`
	PluginID         string                   `json:"plugin_id,omitempty"`
	PluginKey        string                   `json:"-"`
	PluginActive     bool                     `json:"plugin_active,omitempty"`
	SquarePosters    bool                     `json:"square_posters,omitempty"`
	LastScan         *LastScan                `json:"last_scan,omitempty"`
	FileProblems     *FileProblemCounts       `json:"file_problems,omitempty"`
	CreatedBy        *uuid.UUID               `json:"created_by"`
	CreatedAt        time.Time                `json:"created_at"`
	UpdatedAt        time.Time                `json:"updated_at"`
}

type LibraryPath struct {
	ID        uuid.UUID `json:"id"`
	LibraryID uuid.UUID `json:"library_id"`
	Path      string    `json:"path"`
	Priority  int       `json:"priority"`
	CreatedAt time.Time `json:"created_at"`
}

type LastScan struct {
	Status     string      `json:"status"`
	FinishedAt time.Time   `json:"finished_at"`
	Result     *ScanResult `json:"result,omitempty"`
}

// What one scan changed, with the files it was the first to find unreadable as Failed. Problems describe the whole library after it
type ScanResult struct {
	Added    int               `json:"added"`
	Replaced int               `json:"replaced"`
	Removed  int               `json:"removed"`
	Failed   int               `json:"failed"`
	Problems FileProblemCounts `json:"problems"`
}

type FileProblemCounts struct {
	Unreadable int `json:"unreadable"`
	Duplicates int `json:"duplicates"`
	Unnumbered int `json:"unnumbered"`
}

const (
	FileUnreadable = "unreadable"
	FileDuplicate  = "duplicate"
	FileUnnumbered = "unnumbered"
)

// Paths are relative to the media root. Plays names the file that a duplicate lost its episode to
type FileProblem struct {
	Kind  string `json:"kind"`
	Path  string `json:"path"`
	Plays string `json:"plays,omitempty"`
}

// Only the single-job endpoint fills Logs and LogEntries. Job lists and the jobs socket carry no log
type LibraryJob struct {
	ID          uuid.UUID      `json:"id"`
	LibraryID   uuid.UUID      `json:"library_id"`
	LibraryName string         `json:"library_name,omitempty"`
	JobType     string         `json:"job_type"`
	Status      string         `json:"status"`
	Progress    int            `json:"progress"`
	CurrentItem string         `json:"current_item,omitempty"`
	Payload     map[string]any `json:"payload"`
	Result      *ScanResult    `json:"result,omitempty"`
	Logs        *string        `json:"logs,omitempty"`
	LogEntries  int            `json:"log_entries,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	StartedAt   *time.Time     `json:"started_at"`
	CompletedAt *time.Time     `json:"completed_at"`
}

type MediaFile struct {
	ID              uuid.UUID  `json:"id"`
	MediaID         uuid.UUID  `json:"media_id"`
	FilePath        string     `json:"file_path"`
	Title           *string    `json:"title,omitempty"`
	Artist          *string    `json:"artist,omitempty"`
	TrackNumber     *int       `json:"track_number,omitempty"`
	DiscNumber      *int       `json:"disc_number,omitempty"`
	FileSize        *int64     `json:"file_size"`
	MimeType        *string    `json:"mime_type"`
	DurationSeconds *int       `json:"duration_seconds"`
	VideoCodec      *string    `json:"video_codec,omitempty"`
	AudioCodec      *string    `json:"audio_codec,omitempty"`
	Width           *int       `json:"width,omitempty"`
	Height          *int       `json:"height,omitempty"`
	Container       *string    `json:"container,omitempty"`
	ReplayGainTrack *float64   `json:"replaygain_track_gain,omitempty"`
	ReplayGainAlbum *float64   `json:"replaygain_album_gain,omitempty"`
	MissingSince    *time.Time `json:"missing_since,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

type TVSeries struct {
	ID            uuid.UUID `json:"id"`
	MediaID       uuid.UUID `json:"media_id"`
	TotalSeasons  int       `json:"total_seasons"`
	TotalEpisodes int       `json:"total_episodes"`
	RootPath      *string   `json:"root_path"`
}

type TVSeason struct {
	ID           uuid.UUID  `json:"id"`
	SeriesID     uuid.UUID  `json:"series_id"`
	SeasonNumber int        `json:"season_number"`
	Title        *string    `json:"title"`
	Overview     *string    `json:"overview"`
	PosterURL    *string    `json:"poster_url"`
	AirDate      *time.Time `json:"air_date"`
	EpisodeCount int        `json:"episode_count"`
	CreatedAt    time.Time  `json:"created_at"`
	FolderPath   *string    `json:"folder_path"`

	Episodes []TVEpisode `json:"episodes,omitempty"`
}

type TVEpisode struct {
	ID              uuid.UUID            `json:"id"`
	SeasonID        uuid.UUID            `json:"season_id"`
	EpisodeNumber   int                  `json:"episode_number"`
	Title           *string              `json:"title"`
	Overview        *string              `json:"overview"`
	StillURL        *string              `json:"still_url"`
	AirDate         *time.Time           `json:"air_date"`
	DurationMinutes *int                 `json:"duration_minutes"`
	FilePath        *string              `json:"file_path"`
	MediaFileID     *uuid.UUID           `json:"media_file_id"`
	AudioTracks     []MediaAudioTrack    `json:"audio_tracks,omitempty"`
	SubtitleTracks  []MediaSubtitleTrack `json:"subtitle_tracks,omitempty"`
	MissingSince    *time.Time           `json:"missing_since,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
}

type MediaAudioTrack struct {
	MediaFileID uuid.UUID `json:"media_file_id"`
	TrackIndex  int       `json:"track_index"`
	Language    *string   `json:"language"`
	Codec       *string   `json:"codec"`
	Channels    *string   `json:"channels"`
	Bitrate     *int      `json:"bitrate"`
	Default     bool      `json:"default_track"`
	Forced      bool      `json:"forced_track"`
	CreatedAt   time.Time `json:"created_at"`
}

type MediaSubtitleTrack struct {
	MediaFileID uuid.UUID `json:"media_file_id"`
	TrackIndex  int       `json:"track_index"`
	Language    *string   `json:"language"`
	Codec       *string   `json:"codec"`
	Default     bool      `json:"default_track"`
	Forced      bool      `json:"forced_track"`
	Title       *string   `json:"title,omitempty"`
	External    bool      `json:"external,omitempty"`
	BurnIn      bool      `json:"burn_in,omitempty"`
	Playable    bool      `json:"playable"`
	CreatedAt   time.Time `json:"created_at"`
}

type Genre struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type MetadataSettings struct {
	ProviderPriority     []string             `json:"provider_priority"`
	StoreMode            string               `json:"store_mode"`
	ProviderLanguage     string               `json:"-"`
	PreferLocal          bool                 `json:"prefer_local"`
	WriteNFO             bool                 `json:"write_nfo"`
	RatingProvider       string               `json:"rating_provider"`
	MatchStrictness      string               `json:"match_strictness,omitempty"`
	CertificationCountry string               `json:"certification_country,omitempty"`
	CastLocalImages      *bool                `json:"cast_local_images,omitempty"`
	OnlineTrailers       *bool                `json:"online_trailers,omitempty"`
	Providers            MetadataProviderKeys `json:"providers"`
}

type MetadataProviderKeys struct {
	TMDBAPIKey     string `json:"tmdb_api_key"`
	TVDBAPIKey     string `json:"tvdb_api_key"`
	TVDBPin        string `json:"tvdb_pin,omitempty"`
	OMDbAPIKey     string `json:"omdb_api_key"`
	AudioDBAPIKey  string `json:"audiodb_api_key"`
	DiscogsToken   string `json:"discogs_token,omitempty"`
	FanartTVAPIKey string `json:"fanarttv_api_key,omitempty"`
}

type MetadataLibrarySettings struct {
	ProviderPriority []string `json:"provider_priority,omitempty"`
	LookupsEnabled   *bool    `json:"lookups_enabled,omitempty"`
}

// TrickplayInterval is in seconds, 10 or 5
type TranscodingSettings struct {
	TrickplayInterval    int     `json:"trickplay_interval"`
	SegmentDuration      float64 `json:"segment_duration"`
	MaxRemoteHeight      int     `json:"max_remote_height"`
	MaxRemoteBitrateKbps int     `json:"max_remote_bitrate_kbps"`
	DirectPlayBitrateCap bool    `json:"direct_play_bitrate_cap"`
	SubtitleBurnIn       *bool   `json:"subtitle_burn_in,omitempty"`
	HWAccelOverride      string  `json:"hw_accel_override"`
	SoftwarePreset       string  `json:"software_preset"`
	HLSCacheMaxGB        float64 `json:"hls_cache_max_gb"`
	TrickplayCacheMaxGB  float64 `json:"trickplay_cache_max_gb"`
	DownloadCacheMaxGB   float64 `json:"download_cache_max_gb"`
}

// Nil counts as enabled, since burn-in stays on until an admin turns it off
func (t TranscodingSettings) SubtitleBurnInEnabled() bool {
	return t.SubtitleBurnIn == nil || *t.SubtitleBurnIn
}

type ServerSettings struct {
	DefaultLanguage           string   `json:"default_language"`
	DefaultTheme              string   `json:"default_theme,omitempty"`
	Timezone                  string   `json:"timezone,omitempty"`
	HourFormat                string   `json:"hour_format,omitempty"`
	Debug                     bool     `json:"debug"`
	MinResumeSeconds          int      `json:"min_resume_seconds"`
	WatchedThresholdPercent   float64  `json:"watched_threshold_percent"`
	MaxConcurrentStreams      int      `json:"max_concurrent_streams"`
	MaxPauseMinutesVideo      int      `json:"max_pause_minutes_video"`
	MaxPauseMinutesAudio      int      `json:"max_pause_minutes_audio"`
	DefaultLibraryIDs         []string `json:"default_library_ids,omitempty"`
	AllowSelfRegistration     bool     `json:"allow_self_registration"`
	RequireRegistrationSecret bool     `json:"require_registration_secret"`
	BrandName                 string   `json:"brand_name,omitempty"`
	BrandLogoPath             string   `json:"brand_logo_path,omitempty"`
	PublicWebURL              string   `json:"public_web_url,omitempty"`
	PublicAPIURL              string   `json:"public_api_url,omitempty"`
	ProblemBannerHidden       bool     `json:"problem_banner_hidden"`
	LocalDiscovery            *bool    `json:"local_discovery_enabled"`
	LocalDiscoveryName        string   `json:"local_discovery_name,omitempty"`
}

// Nil reads as on, so a server announces itself on the home network until an admin turns it off
func (s ServerSettings) LocalDiscoveryEnabled() bool {
	return s.LocalDiscovery == nil || *s.LocalDiscovery
}

// MissingRetentionDays of 0 keeps a missing entry until an admin removes it, and a nil switch is on
type ScannerSettings struct {
	MissingRetentionDays       int   `json:"missing_retention_days"`
	AutoScan                   *bool `json:"auto_scan_enabled"`
	AutoScanIntervalHours      int   `json:"auto_scan_interval_hours"`
	ChangeDetection            *bool `json:"change_detection_enabled"`
	ChangeDetectionPollMinutes int   `json:"change_detection_poll_minutes"`
}

func (s ScannerSettings) AutoScanEnabled() bool {
	return s.AutoScan == nil || *s.AutoScan
}

func (s ScannerSettings) ChangeDetectionEnabled() bool {
	return s.ChangeDetection == nil || *s.ChangeDetection
}

type PluginsSettings struct {
	Channel string `json:"channel"`
}

type JobsSettings struct {
	CastSyncEnabled                 *bool  `json:"cast_sync_enabled"`
	CastSyncIntervalHours           int    `json:"cast_sync_interval_hours"`
	CastSyncMaxMembers              int    `json:"cast_sync_max_members"`
	CastSyncRetryHours              int    `json:"cast_sync_retry_hours"`
	CertificationSyncEnabled        *bool  `json:"certification_sync_enabled"`
	CertificationSyncIntervalHours  int    `json:"certification_sync_interval_hours"`
	TrickplayPregenEnabled          bool   `json:"trickplay_pregen_enabled"`
	TrickplayPregenIntervalHours    int    `json:"trickplay_pregen_interval_hours"`
	TrickplayPregenPauseForPlayback *bool  `json:"trickplay_pregen_pause_for_playback"`
	TrickplayPregenWorkers          int    `json:"trickplay_pregen_workers"`
	TrickplayPregenPriority         string `json:"trickplay_pregen_priority"`
	IntroDetectEnabled              *bool  `json:"intro_detect_enabled"`
	IntroDetectIntervalHours        int    `json:"intro_detect_interval_hours"`
	LyricsFetchEnabled              *bool  `json:"lyrics_fetch_enabled"`
	LyricsFetchIntervalHours        int    `json:"lyrics_fetch_interval_hours"`
	MaintenanceEnabled              *bool  `json:"maintenance_enabled"`
	MaintenanceIntervalHours        int    `json:"maintenance_interval_hours"`
	DatabaseBackupEnabled           *bool  `json:"database_backup_enabled"`
	DatabaseBackupIntervalHours     int    `json:"database_backup_interval_hours"`
	DatabaseBackupKeep              int    `json:"database_backup_keep"`
}

type EmailSettings struct {
	Enabled      bool   `json:"enabled"`
	SMTPHost     string `json:"smtp_host"`
	SMTPPort     int    `json:"smtp_port"`
	SMTPUsername string `json:"smtp_username"`
	SMTPPassword string `json:"-"`
	FromEmail    string `json:"from_email"`
	FromName     string `json:"from_name"`
	UseStartTLS  bool   `json:"use_starttls"`
}
