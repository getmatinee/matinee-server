// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a metadata pass waits for a provider that refuses requests, within its budget and without starving any item

package scanner

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
)

type providerStub func(*http.Request) (int, string)

func (f providerStub) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := f(req)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestARetryWaitsOutAProviderPause(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refusals  int
		attempted bool
		status    string
	}{
		{"the provider answers after its pause", 2, true, "unmatched"},
		{"the provider keeps refusing", 1 << 30, false, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, library, root := newFilesystemScanner(t, "music")
			const path = "Artist/Album/Track.mp3"
			touch(t, root, path)
			album := insertMedia(t, r, library, "Album", "music", path)
			if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_status = 'pending' WHERE id = $1`, album); err != nil {
				t.Fatal(err)
			}
			r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
				return models.MetadataSettings{ProviderPriority: []string{"musicbrainz"}}
			}
			requests := 0
			previous := http.DefaultTransport
			http.DefaultTransport = providerStub(func(*http.Request) (int, string) {
				if requests++; requests <= tc.refusals {
					return http.StatusServiceUnavailable, ""
				}
				return http.StatusOK, `{"release-groups":[]}`
			})
			defer func() { http.DefaultTransport = previous }()

			synctest.Test(t, func(t *testing.T) {
				if err := r.retryUnmatchedLibraryMetadata(t.Context(), library, quietLogger(), nil, time.Time{}); err != nil {
					t.Fatal(err)
				}
			})

			var status string
			var attempted bool
			if err := r.deps.DB.QueryRow(`SELECT metadata_status, metadata_attempted_at IS NOT NULL FROM media WHERE id = $1`, album).Scan(&status, &attempted); err != nil {
				t.Fatal(err)
			}
			if status != tc.status || attempted != tc.attempted {
				t.Errorf("after %d requests the album is %s and attempted %v, want %s and %v", requests, status, attempted, tc.status, tc.attempted)
			}
		})
	}
}

func TestARefreshWaitsOutAProviderPause(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	const path = "Artist/Album/Track.mp3"
	touch(t, root, path)
	insertMedia(t, r, library, "Album", "music", path)
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"musicbrainz"}}
	}
	requests := 0
	previous := http.DefaultTransport
	http.DefaultTransport = providerStub(func(*http.Request) (int, string) {
		if requests++; requests <= 2 {
			return http.StatusServiceUnavailable, ""
		}
		return http.StatusOK, `{"release-groups":[]}`
	})
	defer func() { http.DefaultTransport = previous }()
	var warned []string
	synctest.Test(t, func(t *testing.T) {
		logf := jobLogger(func(level, message string) {
			if level == "warn" {
				warned = append(warned, message)
			}
		})
		if err := r.refreshMusicLibraryMetadata(t.Context(), library, false, logf, nil); err != nil {
			t.Fatal(err)
		}
	})
	if requests < 3 || len(warned) != 0 {
		t.Errorf("after %d requests the refresh warned %q, want the album asked again once the pause ended", requests, warned)
	}
}

func TestProviderWaitsShareOneBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var logged []string
		logf := jobLogger(func(_, message string) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, message)
		})
		pauses := &providerWait{left: 3 * time.Minute}
		started := time.Now()
		for range 3 {
			var workers sync.WaitGroup
			for range metadataFetchWorkers {
				workers.Go(func() {
					if !pauses.wait(t.Context(), logf, time.Minute) {
						t.Error("a worker was refused a wait that fits the budget")
					}
				})
			}
			workers.Wait()
		}
		if spent := time.Since(started); spent != 3*time.Minute || len(logged) != 3 {
			t.Errorf("three shared pauses took %s and logged %q", spent, logged)
		}
		if pauses.wait(t.Context(), logf, time.Minute) || time.Since(started) != 3*time.Minute {
			t.Error("a spent budget still waits")
		}

		pauses = &providerWait{left: 3 * time.Minute}
		if pauses.wait(t.Context(), logf, time.Hour) || time.Since(started) != 3*time.Minute {
			t.Error("a pause longer than the budget is waited for")
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if pauses.wait(cancelled, logf, time.Minute) || time.Since(started) != 3*time.Minute {
			t.Error("a cancelled pass still waits")
		}
	})
}

// Refused items carry no attempt, so sorting by age alone would hand every pass to the same oldest titles
func TestTheRetryStartsWithItemsNobodyAskedAbout(t *testing.T) {
	r, library, root := newFilesystemScanner(t, "music")
	r.deps.MetadataSettingsForLibrary = func(*models.Library) models.MetadataSettings {
		return models.MetadataSettings{ProviderPriority: []string{"local"}}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, item := range []struct {
		title     string
		attempted any
	}{
		{"asked last week", base.AddDate(0, 1, 0)},
		{"asked last month", base},
		{"never asked, older", nil},
		{"never asked, newer", nil},
	} {
		path := "Artist/" + item.title + "/Track.mp3"
		touch(t, root, path)
		id := insertMedia(t, r, library, item.title, "music", path)
		if _, err := r.deps.DB.Exec(`UPDATE media SET metadata_attempted_at = $2, created_at = $3 WHERE id = $1`, id, item.attempted, base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	// The first items are held until every worker has one, so no worker can overtake another
	var mu sync.Mutex
	var first []string
	all := make(chan struct{})
	report := func(_ int, title string) {
		mu.Lock()
		if len(first) == metadataFetchWorkers {
			mu.Unlock()
			return
		}
		if first = append(first, title); len(first) == metadataFetchWorkers {
			close(all)
		}
		mu.Unlock()
		<-all
	}
	if err := r.retryUnmatchedLibraryMetadata(t.Context(), library, quietLogger(), report, time.Time{}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(first)
	if want := []string{"asked last month", "never asked, newer", "never asked, older"}; !slices.Equal(first, want) {
		t.Errorf("the first items were %q, want %q", first, want)
	}
}
