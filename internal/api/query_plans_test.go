// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the indexes behind the hot listing and playback queries

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The plan text of SQLite, which names the index of every table it reads
func (f *authzFixture) sqlitePlan(t *testing.T, query string, args ...any) string {
	t.Helper()
	if database.SQLDialect().Name() != string(database.BackendSQLite) {
		t.Skip("the plan text is read in its SQLite form")
	}
	rows, err := f.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	return strings.Join(plan, "\n")
}

func TestTitlePagesOfALibraryAreReadFromTheSortIndex(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	for _, title := range []string{"The Matrix", "Alien", "Zorro"} {
		f.seedTitledMovie(t, libraryID, title)
	}
	if err := EnsureListingIndexes(f.db); err != nil {
		t.Fatalf("ensure indexes: %v", err)
	}
	if err := EnsureListingIndexes(f.db); err != nil {
		t.Fatalf("a second start must find the index in place: %v", err)
	}
	for _, order := range []string{"asc", "desc"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/api/media?library_id="+libraryID.String()+"&sort=title&order="+order, nil)
		c.Set("user_id", f.viewer.String())
		listing, ok := f.server.mediaListing(c)
		if !ok {
			t.Fatal("the listing was refused")
		}
		plan := f.sqlitePlan(t, "SELECT m.id"+listing.scope+" ORDER BY "+listing.orderBy()+" LIMIT 60", listing.args...)
		if !strings.Contains(plan, "media_library_title_sort_idx") {
			t.Errorf("order %s is not read from the sort index, so every page sorts the whole library:\n%s", order, plan)
		}
	}
}

func TestTheNewestEpisodeOfASeriesIsReadFromItsIndex(t *testing.T) {
	f := newAuthzFixture(t)
	plan := f.sqlitePlan(t, "SELECT m.id FROM media m WHERE m.library_id = $1 ORDER BY "+sortExpr("created_at")+" DESC LIMIT 20", f.seedLibrary(t, true))
	if !strings.Contains(plan, "COVERING INDEX tv_episodes_added_idx") {
		t.Errorf("Recently added reads the full row of every episode:\n%s", plan)
	}
}

func TestActiveStreamsOfAnAccountAreFoundByAccountAndTime(t *testing.T) {
	f := newAuthzFixture(t)
	plan := f.sqlitePlan(t, f.server.activeTitlesQuery(), f.viewer)
	if !strings.Contains(plan, "playback_state_user_updated_idx") {
		t.Errorf("the admission check reads every state of the account:\n%s", plan)
	}
	plan = f.sqlitePlan(t, `SELECT media_file_id FROM playback_state WHERE user_id = $1 AND device_id = $2 AND media_file_id <> $3
		AND updated_at > NOW() - INTERVAL '`+activeStreamsWindow+`'`, f.viewer, "web-device", uuid.New())
	if !strings.Contains(plan, "playback_state_user_updated_idx") {
		t.Errorf("retiring the other streams of a device reads every state of the account:\n%s", plan)
	}
}

func TestRecentlyPlayedMusicCoversTheLastYear(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := f.seedLibrary(t, true)
	played := func(title string, ago time.Duration) uuid.UUID {
		album := f.seedMedia(t, libraryID, "music")
		f.exec(`UPDATE media SET title = $2 WHERE id = $1`, album, title)
		file := f.seedFile(t, album, 1)
		f.exec(`INSERT INTO playback_state (user_id, media_file_id, current_time_seconds, last_played_at) VALUES ($1, $2, 30, $3)`,
			f.viewer, file, time.Now().Add(-ago))
		return album
	}
	recent := played("Last week", 7*24*time.Hour)
	older := played("Eleven months ago", 330*24*time.Hour)
	played("Two years ago", 2*365*24*time.Hour)

	recorder := f.do(t, http.MethodGet, "/api/music/recent", "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/music/recent answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var albums []struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &albums); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var got []uuid.UUID
	for _, album := range albums {
		got = append(got, album.ID)
	}
	if len(got) != 2 || got[0] != recent || got[1] != older {
		t.Errorf("got %v, want the album of last week before the one of eleven months ago and nothing older", got)
	}
}
