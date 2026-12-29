// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the remembered subtitle timing offset

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func (f *authzFixture) subtitleOffset(t *testing.T, method string, fileID uuid.UUID, body, token string) (int, int) {
	t.Helper()
	recorder := f.do(t, method, "/api/playback/subtitle-offset/"+fileID.String(), body, token, false)
	var answer struct {
		OffsetMs int `json:"offset_ms"`
	}
	if recorder.Code == http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
	}
	return recorder.Code, answer.OffsetMs
}

// The next evening has to start in sync again, so the offset belongs to the account and the file and to nobody else
func TestSubtitleOffsetIsRememberedPerAccountAndFile(t *testing.T) {
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	file := f.seedFile(t, f.seedMedia(t, library, "movie"), 1)
	other := f.seedFile(t, f.seedMedia(t, library, "movie"), 1)

	if code, offset := f.subtitleOffset(t, http.MethodGet, file, "", f.viewerToken); code != http.StatusOK || offset != 0 {
		t.Fatalf("a file nobody adjusted answered %d with %d ms", code, offset)
	}
	if code, offset := f.subtitleOffset(t, http.MethodPut, file, `{"offset_ms": -1250}`, f.viewerToken); code != http.StatusOK || offset != -1250 {
		t.Fatalf("saving answered %d with %d ms", code, offset)
	}
	cases := []struct {
		name  string
		file  uuid.UUID
		token string
		want  int
	}{
		{"the viewer reads back the offset", file, f.viewerToken, -1250},
		{"another file of the same viewer keeps none", other, f.viewerToken, 0},
		{"another account on the same file keeps none", file, f.adminToken, 0},
	}
	for _, tc := range cases {
		if _, got := f.subtitleOffset(t, http.MethodGet, tc.file, "", tc.token); got != tc.want {
			t.Errorf("%s: got %d ms, want %d", tc.name, got, tc.want)
		}
	}

	recorder := f.do(t, http.MethodGet, "/api/media-files/"+file.String()+"/tracks", "", f.viewerToken, false)
	var tracks struct {
		SubtitleOffsetMs int `json:"subtitle_offset_ms"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &tracks); err != nil || tracks.SubtitleOffsetMs != -1250 {
		t.Errorf("the track list carries %d ms (%v), want the stored -1250: %s", tracks.SubtitleOffsetMs, err, recorder.Body.String())
	}

	if _, offset := f.subtitleOffset(t, http.MethodPut, file, `{"offset_ms": 0}`, f.viewerToken); offset != 0 {
		t.Errorf("resetting answered %d ms", offset)
	}
	var rows int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM subtitle_offsets WHERE media_file_id = $1`, file).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("a reset left %d rows behind (%v)", rows, err)
	}
}

func TestSubtitleOffsetIsClampedAndGuarded(t *testing.T) {
	f := newAuthzFixture(t)
	granted := f.seedFile(t, f.seedMedia(t, f.seedLibrary(t, true), "movie"), 1)
	foreign := f.seedFile(t, f.seedMedia(t, f.seedLibrary(t, false), "movie"), 1)

	if _, offset := f.subtitleOffset(t, http.MethodPut, granted, `{"offset_ms": 9000000}`, f.viewerToken); offset != subtitleOffsetLimitMs {
		t.Errorf("a huge offset was stored as %d ms, want the %d ms limit", offset, subtitleOffsetLimitMs)
	}
	if code, _ := f.subtitleOffset(t, http.MethodPut, granted, `{}`, f.viewerToken); code != http.StatusBadRequest {
		t.Errorf("a body without offset_ms answered %d, want 400", code)
	}
	if code, _ := f.subtitleOffset(t, http.MethodPut, foreign, `{"offset_ms": 500}`, f.viewerToken); code != http.StatusNotFound {
		t.Errorf("a file in an ungranted library answered %d, want 404", code)
	}
}
