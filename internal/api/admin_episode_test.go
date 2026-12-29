// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the episode editor, where a field left out keeps its value and an empty one clears it

package api

import (
	"database/sql"
	"net/http"
	"testing"
)

func TestTheEpisodeEditorTouchesOnlyTheFieldsItSends(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.MediaPath = t.TempDir()
	first, _ := f.seedEpisodes(t, f.seedLibrary(t, true))
	var media, episode string
	if err := f.db.QueryRow(`SELECT mf.media_id, te.id FROM media_files mf JOIN tv_episodes te ON te.media_file_id = mf.id WHERE mf.id = $1`, first).Scan(&media, &episode); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		body, title, overview string
		dated                 bool
	}{
		{`{"title":"One","overview":"What happens","air_date":"2020-03-04"}`, "One", "What happens", true},
		{`{"title":"Uno"}`, "Uno", "What happens", true},
		{`{"title":"Uno","overview":""}`, "Uno", "", true},
		{`{"title":"Uno","air_date":""}`, "Uno", "", false},
	} {
		got := f.do(t, http.MethodPatch, "/api/admin/media/"+media+"/episodes/"+episode+"/metadata", step.body, f.adminToken, false)
		if got.Code != http.StatusOK {
			t.Fatalf("%s answered %d: %s", step.body, got.Code, got.Body.String())
		}
		var title string
		var overview sql.NullString
		var aired sql.NullTime
		if err := f.db.QueryRow(`SELECT title, overview, air_date FROM tv_episodes WHERE id = $1`, episode).Scan(&title, &overview, &aired); err != nil {
			t.Fatal(err)
		}
		if title != step.title || overview.String != step.overview || aired.Valid != step.dated {
			t.Errorf("after %s the episode is %q, %q, dated %v", step.body, title, overview.String, aired.Valid)
		}
	}
}
