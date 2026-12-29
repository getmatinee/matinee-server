// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Large catalog checks exercise the real listing routes and report their query plans

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestCatalogAtReleaseScale(t *testing.T) {
	value := os.Getenv("MATINEE_TEST_CATALOG_SIZE")
	if value == "" {
		t.Skip("set MATINEE_TEST_CATALOG_SIZE to 10000 or 100000")
	}
	count, err := strconv.Atoi(value)
	if err != nil || count != 10000 && count != 100000 {
		t.Fatal("catalog size must be 10000 or 100000")
	}
	f := newAuthzFixture(t)
	library := f.seedLibrary(t, true)
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	media, err := tx.PrepareContext(t.Context(), `INSERT INTO media(id,library_id,title,media_type,tmdb_id) VALUES($1,$2,$3,'movie',$4)`)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	file, err := tx.PrepareContext(t.Context(), `INSERT INTO media_files(media_id,file_path,file_size,mtime,duration_seconds) VALUES($1,$2,1000000,1000,7200)`)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	started := time.Now()
	for i := range count {
		id := uuid.New()
		if _, err := media.ExecContext(t.Context(), id, library, fmt.Sprintf("Film%06d", i), i+1); err != nil {
			t.Fatal(err)
		}
		if _, err := file.ExecContext(t.Context(), id, fmt.Sprintf("movies/%06d.mkv", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Seeded %d items and files in %s on %s", count, time.Since(started), database.SQLDialect().Name())
	f.exec("ANALYZE")
	for _, tc := range []struct {
		query string
		want  int
	}{{"sort=created_at", count}, {"sort=title&order=asc", count}} {
		path := "/api/media?library_id=" + library.String() + "&type=movie&limit=50&" + tc.query
		var timings []time.Duration
		for range 3 {
			started := time.Now()
			response := f.do(t, http.MethodGet, path, "", f.viewerToken, false)
			timings = append(timings, time.Since(started))
			if response.Code != http.StatusOK {
				t.Fatalf("catalog route returned %d: %s", response.Code, response.Body.String())
			}
			var body MediaListResponse
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Total != tc.want || len(body.Media) != min(50, tc.want) {
				t.Fatalf("listing lost items: total=%d page=%d", body.Total, len(body.Media))
			}
		}
		slices.Sort(timings)
		t.Logf("%s median=%s max=%s", tc.query, timings[1], timings[2])
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Set("user_id", f.viewer.String())
		listing, ok := f.server.mediaListing(c)
		if !ok {
			t.Fatal("could not inspect the route's query plan")
		}
		prefix := "EXPLAIN "
		if database.SQLDialect().Name() == "sqlite" {
			prefix = "EXPLAIN QUERY PLAN "
		}
		rows, err := f.db.QueryContext(t.Context(), prefix+"SELECT "+mediaSelectColumns+listing.scope+" ORDER BY "+listing.orderBy()+" LIMIT 50", listing.args...)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range pointers {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			t.Logf("plan %v", values)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}

	// The forgiving stage scores every visible title, so its target sits outside the listed library
	f.exec(`INSERT INTO media(id,library_id,title,media_type) VALUES($1,$2,'Johnny English','movie')`, uuid.New(), f.seedLibrary(t, true))
	for round, query := range []string{"Film000001", "johny+english", "johny+english"} {
		// The last round repeats the forgiving search with the candidate lists kept, as a running server answers it
		if round == 2 {
			f.server.searchCandidates.ttl = searchCandidateTTL
		}
		var timings []time.Duration
		for range 3 {
			started := time.Now()
			response := f.do(t, http.MethodGet, "/api/search?q="+query, "", f.viewerToken, false)
			timings = append(timings, time.Since(started))
			var body searchResponse
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK {
				t.Fatalf("search returned %d: %s", response.Code, response.Body.String())
			}
			if len(body.Media) != 1 {
				t.Fatalf("search %s found %d titles, want 1", query, len(body.Media))
			}
		}
		slices.Sort(timings)
		t.Logf("search %s median=%s max=%s kept=%v", query, timings[1], timings[2], f.server.searchCandidates.ttl > 0)
	}
}
