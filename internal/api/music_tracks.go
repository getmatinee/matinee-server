// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Music-track response shape shared by the track listing, favorites, playlists and the car tree, with its scanner

package api

import (
	"database/sql"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Unavailable marks a track a collection keeps while storage cannot offer it, which no client may queue
type MusicTrackResponse struct {
	MediaFileID     string   `json:"media_file_id"`
	TrackTitle      string   `json:"track_title"`
	Artist          *string  `json:"artist,omitempty"`
	TrackNumber     *int     `json:"track_number,omitempty"`
	DiscNumber      *int     `json:"disc_number,omitempty"`
	AlbumID         string   `json:"album_id"`
	AlbumTitle      string   `json:"album_title"`
	PosterURL       *string  `json:"poster_url,omitempty"`
	LibraryID       *string  `json:"library_id,omitempty"`
	DurationSecs    *int     `json:"duration_seconds,omitempty"`
	ReplayGainTrack *float64 `json:"replaygain_track_gain,omitempty"`
	ReplayGainAlbum *float64 `json:"replaygain_album_gain,omitempty"`
	Position        *int     `json:"position,omitempty"`
	Unavailable     bool     `json:"unavailable,omitempty"`
	AlbumArtist     *string  `json:"album_artist,omitempty"`
	AlbumYear       *int     `json:"album_year,omitempty"`
}

// In the order scanMusicTrackRows expects. mf aliases media_files and m the album's media row
const musicTrackColumns = `mf.id, COALESCE(NULLIF(mf.title, ''), mf.file_path), mf.artist, mf.track_number, mf.disc_number,
	       m.id, m.title, m.poster_url, m.library_id, mf.duration_seconds, mf.replaygain_track_gain, mf.replaygain_album_gain, mf.file_path,
	       mf.missing_since IS NOT NULL, m.album_artist, m.release_date`

// Rows that do not scan fail the read, since a short list would look complete
func (s *Server) scanMusicTrackRows(rows *sql.Rows) ([]MusicTrackResponse, error) {
	tracks := []MusicTrackResponse{}
	for rows.Next() {
		var t MusicTrackResponse
		var trackNum, discNum sql.NullInt32
		var poster, artist sql.NullString
		var libID uuid.NullUUID
		var dur sql.NullInt32
		var trackGain, albumGain sql.NullFloat64
		var filePath string
		var albumArtist sql.NullString
		var released sql.NullTime
		if err := rows.Scan(&t.MediaFileID, &t.TrackTitle, &artist, &trackNum, &discNum, &t.AlbumID, &t.AlbumTitle, &poster, &libID, &dur, &trackGain, &albumGain, &filePath, &t.Unavailable, &albumArtist, &released); err != nil {
			return nil, err
		}
		if albumArtist.Valid && albumArtist.String != "" {
			t.AlbumArtist = &albumArtist.String
		}
		if released.Valid {
			year := released.Time.Year()
			t.AlbumYear = &year
		}
		if t.TrackTitle == filePath || strings.Contains(t.TrackTitle, "/") {
			t.TrackTitle = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
			t.TrackTitle = strings.ReplaceAll(t.TrackTitle, "_", " ")
		}
		if artist.Valid && artist.String != "" {
			t.Artist = &artist.String
		}
		if trackNum.Valid {
			v := int(trackNum.Int32)
			t.TrackNumber = &v
		}
		if discNum.Valid {
			v := int(discNum.Int32)
			t.DiscNumber = &v
		}
		if poster.Valid {
			t.PosterURL = &poster.String
		}
		if libID.Valid {
			s := libID.UUID.String()
			t.LibraryID = &s
		}
		if dur.Valid {
			v := int(dur.Int32)
			t.DurationSecs = &v
		}
		if trackGain.Valid {
			v := trackGain.Float64
			t.ReplayGainTrack = &v
		}
		if albumGain.Valid {
			v := albumGain.Float64
			t.ReplayGainAlbum = &v
		}
		tracks = append(tracks, t)
	}
	return tracks, rows.Err()
}
