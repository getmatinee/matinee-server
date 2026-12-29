// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the admin series view, where every episode carries its file with that file's own tracks

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestAdminSeriesMetadataCarriesEpisodeFilesWithTracks(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	first, second := f.seedEpisodes(t, libraryID)
	f.exec(`INSERT INTO media_audio_tracks (media_file_id, track_index, language, codec) VALUES ($1, 1, 'eng', 'aac'), ($1, 2, 'ger', 'ac3')`, first)
	f.exec(`INSERT INTO media_subtitle_tracks (media_file_id, track_index, language, codec) VALUES ($1, 3, 'eng', 'subrip')`, first)
	var seriesMediaID uuid.UUID
	if err := f.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, first).Scan(&seriesMediaID); err != nil {
		t.Fatal(err)
	}

	recorder := f.do(t, http.MethodGet, "/api/admin/media/"+seriesMediaID.String()+"/metadata", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin metadata answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Seasons []struct {
			Episodes []struct {
				MediaFileID uuid.UUID `json:"media_file_id"`
				File        *struct {
					ID             uuid.UUID                `json:"id"`
					FilePath       string                   `json:"file_path"`
					AudioTracks    []struct{ Codec string } `json:"audio_tracks"`
					SubtitleTracks []struct{ Codec string } `json:"subtitle_tracks"`
				} `json:"file"`
			} `json:"episodes"`
		} `json:"seasons"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Seasons) != 1 || len(body.Seasons[0].Episodes) != 2 {
		t.Fatalf("expected one season with two episodes, got %s", recorder.Body.String())
	}
	for _, ep := range body.Seasons[0].Episodes {
		if ep.File == nil || ep.File.ID != ep.MediaFileID || ep.File.FilePath == "" {
			t.Fatalf("episode %s lacks its file: %s", ep.MediaFileID, recorder.Body.String())
		}
		switch ep.MediaFileID {
		case first:
			if len(ep.File.AudioTracks) != 2 || ep.File.AudioTracks[0].Codec != "aac" || ep.File.AudioTracks[1].Codec != "ac3" {
				t.Errorf("first episode audio tracks = %+v, want aac then ac3", ep.File.AudioTracks)
			}
			if len(ep.File.SubtitleTracks) != 1 || ep.File.SubtitleTracks[0].Codec != "subrip" {
				t.Errorf("first episode subtitle tracks = %+v, want subrip", ep.File.SubtitleTracks)
			}
		case second:
			if len(ep.File.AudioTracks) != 0 || len(ep.File.SubtitleTracks) != 0 {
				t.Errorf("second episode borrowed tracks from the first: %+v %+v", ep.File.AudioTracks, ep.File.SubtitleTracks)
			}
		default:
			t.Errorf("unexpected episode file %s", ep.MediaFileID)
		}
	}
}
