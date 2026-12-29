// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that every media answer carries the stored lock and TVDB id, which a client reads to tell a locked item from an unmatched one

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The first object in an answer of any shape whose id matches
func findMediaAnswer(value any, id string) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		if v["id"] == id {
			return v
		}
		for _, child := range v {
			if found := findMediaAnswer(child, id); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range v {
			if found := findMediaAnswer(child, id); found != nil {
				return found
			}
		}
	}
	return nil
}

func TestMediaAnswersCarryTheStoredLockAndTVDBID(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	locked := f.seedMedia(t, libraryID, "tv_series")
	open := f.seedMedia(t, libraryID, "tv_series")
	for _, mediaID := range []uuid.UUID{locked, open} {
		f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, uuid.New(), mediaID)
	}
	f.exec(`UPDATE media SET metadata_locked = TRUE, tvdb_id = 81189 WHERE id = $1`, locked)

	answers := []struct{ name, path string }{
		{"the media detail", "/api/media/" + locked.String()},
		{"the media listing", "/api/media?library_id=" + libraryID.String()},
		{"the series detail", "/api/tv/" + locked.String()},
		{"the series listing", "/api/tv?library_id=" + libraryID.String()},
		{"the recent items of the library", "/api/libraries/" + libraryID.String() + "/recent"},
	}
	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			path := answer.path
			recorder := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
			if recorder.Code != http.StatusOK {
				t.Fatalf("%s answered %d: %s", path, recorder.Code, recorder.Body.String())
			}
			var body any
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			got := findMediaAnswer(body, locked.String())
			if got == nil {
				t.Fatalf("%s holds no item %s: %s", path, locked, recorder.Body.String())
			}
			if got["metadata_locked"] != true {
				t.Errorf("metadata_locked = %v, want true", got["metadata_locked"])
			}
			if got["tvdb_id"] != float64(81189) {
				t.Errorf("tvdb_id = %v, want 81189", got["tvdb_id"])
			}
			if other := findMediaAnswer(body, open.String()); other != nil && other["metadata_locked"] != false {
				t.Errorf("the unlocked series answers metadata_locked = %v", other["metadata_locked"])
			}
		})
	}
}
