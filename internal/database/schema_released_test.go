// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The base schema of the first public release. It follows baseSchema until then and never changes afterwards

package database

var releasedSchema = []string{
	`
CREATE TABLE IF NOT EXISTS schema_version (
    version INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`,
	`
CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username VARCHAR(255) UNIQUE NOT NULL,
    email VARCHAR(255) UNIQUE NOT NULL,
    password_hash VARCHAR(255) NOT NULL,
    is_admin BOOLEAN DEFAULT FALSE,
    first_name VARCHAR(100),
    last_name VARCHAR(100),
    ui_language VARCHAR(10) DEFAULT 'en',
    ui_theme VARCHAR(10) DEFAULT '',
    preferred_audio_language VARCHAR(10),
    preferred_subtitle_language VARCHAR(10),
    subtitles_when_foreign_audio BOOLEAN NOT NULL DEFAULT FALSE,
    autoplay_next BOOLEAN DEFAULT TRUE,
    auto_skip_intro BOOLEAN DEFAULT FALSE,
    autoplay_countdown_seconds INTEGER DEFAULT 10,
    subtitle_size VARCHAR(16) NOT NULL DEFAULT 'medium',
    subtitle_color VARCHAR(16) NOT NULL DEFAULT 'white',
    subtitle_background VARCHAR(16) NOT NULL DEFAULT 'translucent',
    locked BOOLEAN NOT NULL DEFAULT FALSE,
    totp_secret TEXT,
    totp_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    kids_profile_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    kids_pin_hash VARCHAR(255),
    kids_max_age SMALLINT NOT NULL DEFAULT 12,
    profile_pin_hash VARCHAR(255),
    avatar_file VARCHAR(64),
    auth_provider VARCHAR(100) NOT NULL DEFAULT '',
    auth_external_id TEXT,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS users_username_fold_idx ON users (LOWER(username));
CREATE UNIQUE INDEX IF NOT EXISTS users_email_fold_idx ON users (LOWER(email));
`,
	`
CREATE TABLE IF NOT EXISTS libraries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name VARCHAR(255) NOT NULL,
    library_type VARCHAR(50) NOT NULL CHECK (library_type IN ('movie', 'tv', 'music', 'audiobooks', 'other', 'documentary')),
    language VARCHAR(10) DEFAULT 'en-US',
    scanner VARCHAR(100) DEFAULT 'matinee-default',
    advanced_settings JSONB DEFAULT '{}'::jsonb,
    metadata_settings JSONB DEFAULT '{}'::jsonb,
    sort_order INTEGER NOT NULL DEFAULT 0,
    plugin_id VARCHAR(64),
    plugin_key VARCHAR(64),
    square_posters BOOLEAN NOT NULL DEFAULT FALSE,
    newest_first BOOLEAN NOT NULL DEFAULT FALSE,
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS libraries_plugin_idx ON libraries (plugin_id, plugin_key) WHERE plugin_id IS NOT NULL;
`,
	`
CREATE TABLE IF NOT EXISTS library_paths (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    priority INTEGER DEFAULT 0,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(library_id, path)
);
`,
	`
CREATE TABLE IF NOT EXISTS library_jobs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    job_type VARCHAR(50) NOT NULL CHECK (job_type IN ('scan', 'metadata_refresh', 'metadata_review_retry', 'series_episode_refresh')),
    status VARCHAR(50) NOT NULL DEFAULT 'pending',
    progress INTEGER DEFAULT 0,
    current_item TEXT DEFAULT '',
    payload JSONB DEFAULT '{}'::jsonb,
    result JSONB,
    logs TEXT,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS library_jobs_status_idx ON library_jobs (status, created_at);
CREATE INDEX IF NOT EXISTS library_jobs_library_idx ON library_jobs (library_id);
`,
	`
CREATE TABLE IF NOT EXISTS media (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id UUID REFERENCES libraries(id) ON DELETE CASCADE,
    title VARCHAR(500) NOT NULL,
    overview TEXT,
    original_language VARCHAR(10),
    release_date DATE,
    poster_url VARCHAR(500),
    backdrop_url VARCHAR(500),
    poster_chosen BOOLEAN NOT NULL DEFAULT FALSE,
    backdrop_chosen BOOLEAN NOT NULL DEFAULT FALSE,
    media_type VARCHAR(50) NOT NULL CHECK (media_type IN ('movie', 'tv_series', 'documentary', 'documentary_series', 'music', 'audiobook')),
    album_artist VARCHAR(500),
    book_series VARCHAR(255),
    narrator VARCHAR(500),
    book_number NUMERIC(8,2),
    imdb_id VARCHAR(50),
    tmdb_id INTEGER,
    tvdb_id INTEGER,
    musicbrainz_id VARCHAR(64),
    audiodb_id VARCHAR(32),
    discogs_id VARCHAR(32),
    audible_asin VARCHAR(20),
    storytel_id VARCHAR(32),
    rating_average DECIMAL(3,1),
    rating_count INTEGER DEFAULT 0,
    duration_minutes INTEGER,
    metadata_status VARCHAR(16) NOT NULL DEFAULT 'pending',
    metadata_attempted_at TIMESTAMPTZ,
    metadata_locked BOOLEAN NOT NULL DEFAULT FALSE,
    cast_synced_at TIMESTAMPTZ,
    cast_sync_error TEXT,
    certification VARCHAR(50),
    certification_age SMALLINT,
    tagline TEXT,
    production_status VARCHAR(50),
    studios TEXT,
    director VARCHAR(500),
    homepage VARCHAR(500),
    trailer_url VARCHAR(500),
    trailers TEXT,
    missing_since TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS media_library_idx ON media (library_id);
CREATE INDEX IF NOT EXISTS media_created_id_idx ON media (created_at DESC, id);
CREATE INDEX IF NOT EXISTS media_type_idx ON media (media_type);
CREATE INDEX IF NOT EXISTS media_metadata_status_idx ON media (metadata_status);
CREATE INDEX IF NOT EXISTS media_book_series_idx ON media (media_type, book_series);
`,
	`
CREATE TABLE IF NOT EXISTS book_series_meta (
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    poster_url VARCHAR(500),
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (library_id, name)
);
`,
	`
CREATE TABLE IF NOT EXISTS media_files (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    file_path VARCHAR(1000) NOT NULL,
    title VARCHAR(500),
    artist VARCHAR(500),
    track_number INTEGER,
    disc_number INTEGER,
    file_size BIGINT,
    mime_type VARCHAR(100),
    duration_seconds INTEGER,
    video_codec VARCHAR(50),
    audio_codec VARCHAR(50),
    width INTEGER,
    height INTEGER,
    container VARCHAR(100),
    mtime BIGINT,
    lyrics TEXT,
    lyrics_source VARCHAR(16),
    lyrics_fetched_at TIMESTAMPTZ,
    replaygain_track_gain DOUBLE PRECISION,
    replaygain_album_gain DOUBLE PRECISION,
    genres TEXT,
    isrc VARCHAR(20),
    segments_analysed_at TIMESTAMPTZ,
    missing_since TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS media_files_path_idx ON media_files (file_path);
CREATE INDEX IF NOT EXISTS media_files_isrc_idx ON media_files(isrc) WHERE isrc IS NOT NULL AND isrc <> '';
CREATE INDEX IF NOT EXISTS media_files_media_idx ON media_files (media_id);
`,
	`
CREATE TABLE IF NOT EXISTS media_extras (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    extra_type VARCHAR(20) NOT NULL CHECK (extra_type IN ('trailer', 'featurette', 'behind_the_scenes', 'deleted_scene', 'interview', 'scene', 'short', 'other')),
    title VARCHAR(500) NOT NULL DEFAULT '',
    file_path VARCHAR(1000) NOT NULL,
    file_size BIGINT,
    mtime BIGINT,
    duration_seconds INTEGER,
    width INTEGER,
    height INTEGER,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS media_extras_path_idx ON media_extras (file_path);
CREATE INDEX IF NOT EXISTS media_extras_media_idx ON media_extras (media_id);
`,
	`
CREATE VIEW playable_files AS
    SELECT id, media_id, file_path, duration_seconds, missing_since, FALSE AS is_extra FROM media_files
    UNION ALL
    SELECT id, media_id, file_path, duration_seconds, NULL AS missing_since, TRUE AS is_extra FROM media_extras;
`,
	`
CREATE TABLE IF NOT EXISTS media_file_probes (
    media_file_id UUID PRIMARY KEY REFERENCES media_files(id) ON DELETE CASCADE,
    file_size BIGINT NOT NULL,
    mtime BIGINT NOT NULL,
    unreadable BOOLEAN NOT NULL DEFAULT FALSE
);
`,
	`
CREATE TABLE IF NOT EXISTS media_file_fingerprints (
    media_file_id UUID PRIMARY KEY REFERENCES media_files(id) ON DELETE CASCADE,
    file_size BIGINT NOT NULL,
    mtime_ns BIGINT NOT NULL,
    fingerprint VARCHAR(67) NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS intro_analysis_failures (
    media_file_id UUID PRIMARY KEY REFERENCES media_files(id) ON DELETE CASCADE,
    file_size BIGINT NOT NULL,
    mtime BIGINT NOT NULL,
    retry_after TIMESTAMPTZ NOT NULL,
    error TEXT NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS media_kind_overrides (
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    dir_path TEXT NOT NULL,
    kind VARCHAR(10) NOT NULL CHECK (kind IN ('movie', 'series')),
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (library_id, dir_path)
);
`,
	`
CREATE TABLE IF NOT EXISTS tv_series (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    total_seasons INTEGER DEFAULT 0,
    total_episodes INTEGER DEFAULT 0,
    root_path TEXT,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(media_id)
);
`,
	`
CREATE TABLE IF NOT EXISTS tv_seasons (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    series_id UUID NOT NULL REFERENCES tv_series(id) ON DELETE CASCADE,
    season_number INTEGER NOT NULL,
    title VARCHAR(500),
    overview TEXT,
    poster_url VARCHAR(500),
    air_date DATE,
    episode_count INTEGER DEFAULT 0,
    folder_path TEXT,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(series_id, season_number)
);
`,
	`
CREATE TABLE IF NOT EXISTS tv_episodes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    season_id UUID NOT NULL REFERENCES tv_seasons(id) ON DELETE CASCADE,
    episode_number INTEGER NOT NULL,
    title VARCHAR(500),
    overview TEXT,
    still_url VARCHAR(500),
    air_date DATE,
    duration_minutes INTEGER,
    file_path TEXT,
    media_file_id UUID REFERENCES media_files(id),
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(season_id, episode_number)
);
CREATE INDEX IF NOT EXISTS tv_episodes_file_idx ON tv_episodes (file_path);
CREATE INDEX IF NOT EXISTS tv_episodes_media_file_idx ON tv_episodes (media_file_id);
CREATE INDEX IF NOT EXISTS tv_episodes_added_idx ON tv_episodes (season_id, created_at);
CREATE INDEX IF NOT EXISTS tv_episodes_arrival_idx ON tv_episodes (created_at, season_id);
`,
	`
CREATE TABLE IF NOT EXISTS tv_episode_parts (
    media_file_id UUID PRIMARY KEY REFERENCES media_files(id) ON DELETE CASCADE,
    episode_id UUID NOT NULL REFERENCES tv_episodes(id) ON DELETE CASCADE,
    part_number INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS tv_episode_parts_episode_idx ON tv_episode_parts (episode_id, part_number);
`,
	`
CREATE TABLE IF NOT EXISTS replaced_files (
    old_file_id UUID PRIMARY KEY,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS replaced_files_media_file_idx ON replaced_files (media_file_id);
`,
	`
CREATE TABLE IF NOT EXISTS episode_metadata_attempts (
    episode_id UUID PRIMARY KEY REFERENCES tv_episodes(id) ON DELETE CASCADE,
    attempted_at TIMESTAMPTZ NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS genres (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name VARCHAR(255) UNIQUE NOT NULL,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
`,
	`
CREATE TABLE IF NOT EXISTS media_genres (
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    genre_id UUID NOT NULL REFERENCES genres(id) ON DELETE CASCADE,
    PRIMARY KEY (media_id, genre_id)
);
CREATE INDEX IF NOT EXISTS media_genres_genre_idx ON media_genres (genre_id);
`,
	`
CREATE TABLE IF NOT EXISTS keywords (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name VARCHAR(255) UNIQUE NOT NULL,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS media_keywords (
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    keyword_id UUID NOT NULL REFERENCES keywords(id) ON DELETE CASCADE,
    PRIMARY KEY (media_id, keyword_id)
);
CREATE INDEX IF NOT EXISTS media_keywords_keyword_idx ON media_keywords (keyword_id);
`,
	`
CREATE TABLE IF NOT EXISTS app_settings (
    key TEXT PRIMARY KEY,
    value JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
`,
	`
CREATE TABLE IF NOT EXISTS media_audio_tracks (
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    track_index INTEGER NOT NULL,
    language VARCHAR(10),
    codec VARCHAR(50),
    channels VARCHAR(20),
    bitrate INTEGER,
    default_track BOOLEAN DEFAULT FALSE,
    forced_track BOOLEAN DEFAULT FALSE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (media_file_id, track_index)
);
`,
	`
CREATE TABLE IF NOT EXISTS media_subtitle_tracks (
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    track_index INTEGER NOT NULL,
    language VARCHAR(10),
    codec VARCHAR(50),
    default_track BOOLEAN DEFAULT FALSE,
    forced_track BOOLEAN DEFAULT FALSE,
    source_path TEXT,
    title VARCHAR(255),
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (media_file_id, track_index)
);
`,
	`
CREATE TABLE IF NOT EXISTS playback_state (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    current_time_seconds DECIMAL(10,2) DEFAULT 0,
    watched BOOLEAN DEFAULT FALSE,
    paused BOOLEAN NOT NULL DEFAULT FALSE,
    paused_since TIMESTAMPTZ,
    device_id TEXT,
    stopped_at TIMESTAMPTZ,
    last_played_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, media_file_id)
);
CREATE INDEX IF NOT EXISTS playback_state_media_file_idx ON playback_state (media_file_id);
CREATE INDEX IF NOT EXISTS playback_state_user_last_played_idx ON playback_state (user_id, last_played_at DESC);
CREATE INDEX IF NOT EXISTS playback_state_user_updated_idx ON playback_state (user_id, updated_at);
CREATE INDEX IF NOT EXISTS playback_state_updated_idx ON playback_state (updated_at);
`,
	`
CREATE TABLE IF NOT EXISTS playback_stops (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    stopped_at BIGINT NOT NULL,
    resumed BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (user_id, media_file_id)
);
CREATE INDEX IF NOT EXISTS playback_stops_at_idx ON playback_stops (stopped_at);
`,
	`
CREATE TABLE IF NOT EXISTS continue_hidden (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    hidden_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (user_id, media_id)
);
CREATE INDEX IF NOT EXISTS continue_hidden_media_idx ON continue_hidden (media_id);
CREATE INDEX IF NOT EXISTS continue_hidden_at_idx ON continue_hidden (hidden_at);
`,
	`
CREATE TABLE IF NOT EXISTS subtitle_offsets (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    offset_ms INTEGER NOT NULL,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, media_file_id)
);
CREATE INDEX IF NOT EXISTS subtitle_offsets_file_idx ON subtitle_offsets (media_file_id);
`,
	`
-- An empty subtitle_language is an explicit off, which is why it is nullable rather than defaulted
CREATE TABLE IF NOT EXISTS series_track_prefs (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    series_media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    audio_language VARCHAR(10),
    subtitle_language VARCHAR(10),
    subtitle_forced BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, series_media_id)
);
CREATE INDEX IF NOT EXISTS series_track_prefs_series_idx ON series_track_prefs (series_media_id);

-- Per-library override of the account's language preferences, where an unset field inherits the account
CREATE TABLE IF NOT EXISTS library_language_prefs (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    audio_language VARCHAR(10),
    subtitle_language VARCHAR(10),
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, library_id)
);

CREATE TABLE IF NOT EXISTS play_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    media_type VARCHAR(50) NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_position_seconds DECIMAL(10,2) NOT NULL DEFAULT 0,
    max_position_seconds DECIMAL(10,2) NOT NULL DEFAULT 0,
    watched_seconds DECIMAL(10,2) NOT NULL DEFAULT 0,
    completed BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS play_events_open_idx ON play_events (user_id, media_file_id, last_heartbeat_at DESC);
CREATE INDEX IF NOT EXISTS play_events_user_started_idx ON play_events (user_id, started_at DESC);
CREATE INDEX IF NOT EXISTS play_events_started_idx ON play_events (started_at DESC);
CREATE INDEX IF NOT EXISTS play_events_media_idx ON play_events (media_id);
CREATE INDEX IF NOT EXISTS play_events_file_idx ON play_events (media_file_id);
`,
	`
CREATE TABLE IF NOT EXISTS registration_secrets (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    secret_hash VARCHAR(64) NOT NULL UNIQUE,
    secret_encrypted TEXT NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_registration_secrets_unused ON registration_secrets(used_at) WHERE used_at IS NULL;
`,
	`
CREATE TABLE IF NOT EXISTS registration_sessions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email VARCHAR(255),
    pin_hash VARCHAR(255),
    verify_token_hash VARCHAR(255),
    secret_validated BOOLEAN DEFAULT FALSE,
    email_verified_at TIMESTAMPTZ,
    registration_secret_id UUID REFERENCES registration_secrets(id),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_registration_sessions_email ON registration_sessions(email);
`,
	`
CREATE TABLE IF NOT EXISTS library_permissions (
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (library_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_library_permissions_user ON library_permissions(user_id);
`,
	`
CREATE TABLE IF NOT EXISTS kids_library_permissions (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    library_id UUID NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, library_id)
);
`,
	`
CREATE TABLE IF NOT EXISTS user_lists (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    is_favorites BOOLEAN NOT NULL DEFAULT FALSE,
    is_public BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS user_lists_user_idx ON user_lists (user_id);
CREATE TABLE IF NOT EXISTS user_list_items (
    list_id UUID NOT NULL REFERENCES user_lists(id) ON DELETE CASCADE,
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    added_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (list_id, media_id)
);
CREATE INDEX IF NOT EXISTS user_list_items_media_idx ON user_list_items (media_id);
CREATE TABLE IF NOT EXISTS user_list_shares (
    list_id UUID NOT NULL REFERENCES user_lists(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (list_id, user_id)
);
CREATE INDEX IF NOT EXISTS user_list_shares_user_idx ON user_list_shares (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS playlists (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    cover_url VARCHAR(500),
    is_public BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS playlists_owner_idx ON playlists (owner_id);
CREATE TABLE IF NOT EXISTS playlist_tracks (
    playlist_id UUID NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    source TEXT,
    external_id TEXT,
    added_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (playlist_id, media_file_id)
);
CREATE INDEX IF NOT EXISTS playlist_tracks_file_idx ON playlist_tracks (media_file_id);
CREATE TABLE IF NOT EXISTS playlist_shares (
    playlist_id UUID NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (playlist_id, user_id)
);
CREATE INDEX IF NOT EXISTS playlist_shares_user_idx ON playlist_shares (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS playlist_ghost_tracks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    playlist_id UUID NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    title VARCHAR(500) NOT NULL,
    artist VARCHAR(500) NOT NULL DEFAULT '',
    album VARCHAR(500) NOT NULL DEFAULT '',
    source VARCHAR(100) NOT NULL DEFAULT '',
    external_id VARCHAR(300) NOT NULL DEFAULT '',
    duration_seconds INTEGER,
    isrc VARCHAR(20),
    added_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS playlist_ghost_tracks_playlist_idx ON playlist_ghost_tracks (playlist_id);
CREATE UNIQUE INDEX IF NOT EXISTS playlist_ghost_tracks_source_idx
    ON playlist_ghost_tracks (playlist_id, source, external_id)
    WHERE source != '' AND external_id != '';
`,
	`
CREATE TABLE IF NOT EXISTS favorite_tracks (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    added_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, media_file_id)
);
CREATE INDEX IF NOT EXISTS favorite_tracks_file_idx ON favorite_tracks (media_file_id);
`,
	`
CREATE TABLE IF NOT EXISTS media_segments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    media_file_id UUID NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    segment_type VARCHAR(16) NOT NULL,
    start_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    end_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    source VARCHAR(16) NOT NULL,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (media_file_id, segment_type)
);
`,
	`
CREATE TABLE IF NOT EXISTS device_tokens (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(200) NOT NULL,
    token_hash VARCHAR(64) NOT NULL UNIQUE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    last_used_at TIMESTAMPTZ,
    last_ip TEXT,
    device_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS device_tokens_user_idx ON device_tokens (user_id);
CREATE INDEX IF NOT EXISTS device_tokens_device_idx ON device_tokens (device_id);
`,
	`
CREATE TABLE IF NOT EXISTS auth_sessions (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS auth_sessions_user_idx ON auth_sessions (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS refresh_tokens (
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash VARCHAR(64) PRIMARY KEY,
    chain UUID NOT NULL REFERENCES auth_sessions(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS refresh_tokens_user_idx ON refresh_tokens (user_id);
CREATE INDEX IF NOT EXISTS refresh_tokens_chain_idx ON refresh_tokens (chain);
`,
	`
CREATE TABLE IF NOT EXISTS refresh_rotations (
    previous_hash VARCHAR(64) PRIMARY KEY,
    replacement_hash VARCHAR(64) NOT NULL UNIQUE,
    chain UUID NOT NULL REFERENCES auth_sessions(id) ON DELETE CASCADE,
    valid_until TIMESTAMPTZ NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS password_resets (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash VARCHAR(64) NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS password_resets_user_idx ON password_resets (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS sign_in_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    succeeded BOOLEAN NOT NULL,
    method VARCHAR(20) NOT NULL,
    ip VARCHAR(64) NOT NULL DEFAULT '',
    user_agent VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS sign_in_events_user_idx ON sign_in_events (user_id, created_at);
`,
	`
CREATE TABLE IF NOT EXISTS email_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    recipient VARCHAR(320) NOT NULL,
    subject TEXT NOT NULL,
    body_text TEXT NOT NULL,
    body_html TEXT NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS email_outbox_status_idx ON email_outbox (status, next_attempt_at);
`,
	`
CREATE TABLE IF NOT EXISTS device_kids_mode (
    device_id TEXT NOT NULL,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    active BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (device_id, user_id)
);
CREATE INDEX IF NOT EXISTS device_kids_mode_user_idx ON device_kids_mode (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS devices (
    device_id TEXT PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name VARCHAR(200) NOT NULL DEFAULT '',
    platform VARCHAR(50) NOT NULL DEFAULT '',
    form_factor VARCHAR(16) NOT NULL DEFAULT '',
    model VARCHAR(100) NOT NULL DEFAULT '',
    os_version VARCHAR(40) NOT NULL DEFAULT '',
    app_version VARCHAR(40) NOT NULL DEFAULT '',
    user_agent VARCHAR(255) NOT NULL DEFAULT '',
    last_seen_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS devices_user_idx ON devices (user_id);
`,
	`
CREATE TABLE IF NOT EXISTS bandwidth_samples (
    minute BIGINT PRIMARY KEY,
    bytes BIGINT NOT NULL DEFAULT 0
);
`,
	`
CREATE TABLE IF NOT EXISTS plugin_registries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    url TEXT NOT NULL UNIQUE,
    name VARCHAR(200) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS plugins (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plugin_id VARCHAR(200) NOT NULL UNIQUE,
    name VARCHAR(300) NOT NULL,
    version VARCHAR(50) NOT NULL,
    registry_url TEXT,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    manifest JSONB NOT NULL DEFAULT '{}'::jsonb,
    config JSONB NOT NULL DEFAULT '{}'::jsonb,
    installed_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS plugin_storage (
    plugin_id VARCHAR(200) NOT NULL,
    key VARCHAR(500) NOT NULL,
    value TEXT,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (plugin_id, key)
);
`,
	`
CREATE TABLE IF NOT EXISTS people (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tmdb_person_id BIGINT UNIQUE,
    name VARCHAR(300) NOT NULL,
    profile_path TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS media_cast (
    media_id UUID NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    person_id UUID NOT NULL REFERENCES people(id) ON DELETE CASCADE,
    character VARCHAR(500) NOT NULL DEFAULT '',
    cast_order INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (media_id, person_id)
);
CREATE INDEX IF NOT EXISTS media_cast_person_idx ON media_cast (person_id);
`,
	`
CREATE TABLE IF NOT EXISTS person_details (
    person_id UUID PRIMARY KEY REFERENCES people(id) ON DELETE CASCADE,
    biography TEXT NOT NULL DEFAULT '',
    lookup_language VARCHAR(16) NOT NULL DEFAULT '',
    birthday DATE,
    deathday DATE,
    place_of_birth VARCHAR(300) NOT NULL DEFAULT '',
    known_for VARCHAR(100) NOT NULL DEFAULT '',
    imdb_id VARCHAR(20) NOT NULL DEFAULT '',
    homepage VARCHAR(500) NOT NULL DEFAULT '',
    fetched_at TIMESTAMPTZ NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS artists (
    name_key VARCHAR(500) PRIMARY KEY,
    name VARCHAR(500) NOT NULL,
    audiodb_id VARCHAR(32) NOT NULL DEFAULT '',
    musicbrainz_id VARCHAR(64) NOT NULL DEFAULT '',
    biography TEXT NOT NULL DEFAULT '',
    lookup_language VARCHAR(16) NOT NULL DEFAULT '',
    country VARCHAR(100) NOT NULL DEFAULT '',
    formed_year INTEGER,
    born_year INTEGER,
    died_year INTEGER,
    genre VARCHAR(200) NOT NULL DEFAULT '',
    website VARCHAR(500) NOT NULL DEFAULT '',
    thumb_path TEXT NOT NULL DEFAULT '',
    fetched_at TIMESTAMPTZ NOT NULL
);
`,
	`
CREATE TABLE IF NOT EXISTS trickplay_sets (
    media_file_id UUID PRIMARY KEY,
    bytes BIGINT NOT NULL,
    published_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS trickplay_sets_published_idx ON trickplay_sets (published_at);
`,
	`
CREATE TABLE IF NOT EXISTS library_stats (
    library_id UUID PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,
    media_counts TEXT NOT NULL DEFAULT '{}',
    episodes INTEGER NOT NULL DEFAULT 0,
    files INTEGER NOT NULL DEFAULT 0,
    missing_files INTEGER NOT NULL DEFAULT 0,
    media_bytes BIGINT NOT NULL DEFAULT 0,
    trickplay_eligible INTEGER NOT NULL DEFAULT 0,
    trickplay_ready INTEGER NOT NULL DEFAULT 0,
    trickplay_bytes BIGINT NOT NULL DEFAULT 0
);
`,
}
