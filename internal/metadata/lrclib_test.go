// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Covers what a lyric has to prove before it is stored on a track

package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

const zeitQuery = `{"title":"Zeit","artist":"Rammstein","album":"Zeit","duration":437}`

func lrclibServer(t *testing.T, handler http.HandlerFunc) *LRCLibProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	lrclibThrottle = requestThrottle{}
	provider := NewLRCLibProvider(context.Background())
	provider.baseURL = server.URL
	return provider
}

func writeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("write body: %v", err)
	}
}

func TestLyricsAreOnlyTakenFromTheSameRecording(t *testing.T) {
	query := LyricsQuery{Title: "Zeit", Artist: "Rammstein", Album: "Zeit", DurationSeconds: 437}
	cases := []struct {
		name   string
		record lrclibRecord
		want   bool
	}{
		{"the same recording",
			lrclibRecord{TrackName: "Zeit", ArtistName: "Rammstein", Duration: 438, PlainLyrics: "Wenn ein Wimpernschlag"}, true},
		{"a length that is seconds apart is still the same rip",
			lrclibRecord{TrackName: "Zeit", ArtistName: "Rammstein", Duration: 435, PlainLyrics: "Wenn ein Wimpernschlag"}, true},
		{"a live take is another recording",
			lrclibRecord{TrackName: "Zeit (Live)", ArtistName: "Rammstein", Duration: 437, PlainLyrics: "Wenn ein Wimpernschlag"}, false},
		{"a remaster is the same recording",
			lrclibRecord{TrackName: "Zeit (Remastered)", ArtistName: "Rammstein", Duration: 437, PlainLyrics: "Wenn ein Wimpernschlag"}, true},
		{"another band with the same song title",
			lrclibRecord{TrackName: "Zeit", ArtistName: "Die Toten Hosen", Duration: 437, PlainLyrics: "Etwas anderes"}, false},
		{"a cut that is a different edit",
			lrclibRecord{TrackName: "Zeit", ArtistName: "Rammstein", Duration: 428, PlainLyrics: "Wenn ein Wimpernschlag"}, false},
		{"the artist credited with a feature still agrees",
			lrclibRecord{TrackName: "Zeit", ArtistName: "Rammstein feat. Someone", Duration: 437, PlainLyrics: "Wenn ein Wimpernschlag"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lyricsResultMatches(query, tc.record.result()); got != tc.want {
				t.Errorf("match = %v, want %v for %s", got, tc.want, zeitQuery)
			}
		})
	}
}

// Two rips of one recording carry the same code, so it settles what the title and the length cannot
func TestARecordingCodeSettlesAMatchTheTitleWouldRefuse(t *testing.T) {
	query := LyricsQuery{Title: "Zeit", Artist: "Rammstein", DurationSeconds: 437, ISRC: "DE-A62-22-00001"}
	record := lrclibRecord{TrackName: "Zeit (Radio Version)", ArtistName: "Rammstein Orchestra", Duration: 300, ISRC: "DEA622200001"}
	if !lyricsResultMatches(query, record.result()) {
		t.Error("a matching recording code must settle the match")
	}
}

func TestLyricsPreferTheTimedText(t *testing.T) {
	result := LyricsResult{Plain: "Wenn ein Wimpernschlag", Synced: "[00:12.00] Wenn ein Wimpernschlag"}
	if got := result.Text(); got != "[00:12.00] Wenn ein Wimpernschlag" {
		t.Errorf("text = %q, want the timed lines", got)
	}
	if got := (LyricsResult{Plain: "Wenn ein Wimpernschlag"}).Text(); got != "Wenn ein Wimpernschlag" {
		t.Errorf("text = %q, want the plain lines", got)
	}
}

func TestLyricsLookupAnswersAndFailures(t *testing.T) {
	query := LyricsQuery{Title: "Zeit", Artist: "Rammstein", Album: "Zeit", DurationSeconds: 437}

	t.Run("a catalog that does not know the track is an answer, not a failure", func(t *testing.T) {
		provider := lrclibServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		result, err := provider.Lyrics(query)
		if err != nil || result != nil {
			t.Errorf("lookup = %v, %v, want no answer and no error", result, err)
		}
	})

	t.Run("a server error leaves the track for the next pass", func(t *testing.T) {
		provider := lrclibServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		if _, err := provider.Lyrics(query); err == nil {
			t.Error("a server error must be reported as one")
		}
	})

	t.Run("a refused request parks the provider", func(t *testing.T) {
		provider := lrclibServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		if _, err := provider.Lyrics(query); !errors.Is(err, ErrProviderBusy) {
			t.Errorf("err = %v, want the busy error", err)
		}
	})

	t.Run("a compilation is found by the search that drops the album", func(t *testing.T) {
		provider := lrclibServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/get" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(t, w, []lrclibRecord{
				{TrackName: "Zeit", ArtistName: "Die Toten Hosen", Duration: 437, PlainLyrics: "Etwas anderes"},
				{TrackName: "Zeit", ArtistName: "Rammstein", Duration: 438, SyncedLyrics: "[00:12.00] Wenn ein Wimpernschlag"},
			})
		})
		result, err := provider.Lyrics(LyricsQuery{Title: "Zeit", Artist: "Rammstein", Album: "Best of 2022", DurationSeconds: 437})
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if result == nil || result.Text() != "[00:12.00] Wenn ein Wimpernschlag" {
			t.Fatalf("result = %v, want the Rammstein recording", result)
		}
	})

	t.Run("an instrumental recording is an answer with no words", func(t *testing.T) {
		provider := lrclibServer(t, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, lrclibRecord{TrackName: "Zeit", ArtistName: "Rammstein", Duration: 437, Instrumental: true})
		})
		result, err := provider.Lyrics(query)
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if result == nil || !result.Instrumental || result.Text() != "" {
			t.Fatalf("result = %v, want an instrumental answer", result)
		}
	})

	t.Run("a track without a duration is never asked about", func(t *testing.T) {
		asked := false
		provider := lrclibServer(t, func(w http.ResponseWriter, _ *http.Request) {
			asked = true
			w.WriteHeader(http.StatusNotFound)
		})
		if _, err := provider.Lyrics(LyricsQuery{Title: "Zeit", Artist: "Rammstein"}); err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if asked {
			t.Error("a track whose answer could not be verified was still looked up")
		}
	})
}
