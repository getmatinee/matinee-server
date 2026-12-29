// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the stored language choices against a real database, where omitted fields and an explicit off are the whole point

package api

import (
	"database/sql"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestSeriesSubtitleForcedPreferenceRoundTrip(t *testing.T) {
	s, db, user := newPrefsServer(t)
	series := newSeries(t, db)
	forced := true
	for _, req := range []trackPrefRequest{
		{SubtitleLanguage: new("ger"), SubtitleForced: &forced},
		{AudioLanguage: new("eng")},
	} {
		if err := s.upsertTrackPrefs("series_track_prefs", "series_media_id", user, series, req); err != nil {
			t.Fatal(err)
		}
	}
	var language string
	var storedForced bool
	if err := db.QueryRow(`SELECT subtitle_language, subtitle_forced FROM series_track_prefs WHERE user_id=$1 AND series_media_id=$2`, user, series).Scan(&language, &storedForced); err != nil {
		t.Fatal(err)
	}
	if language != "ger" || !storedForced {
		t.Fatalf("forced choice lost across an audio-only write: %s %v", language, storedForced)
	}
	tracks := subtitleTracks("ger")
	forcedTrack := tracks[0]
	forcedTrack.Forced = true
	tracks = append(tracks, forcedTrack)
	got, isForced := resolveSubtitle(effectivePreferences{}, &seriesTrackMemory{SubtitleLanguage: &language, SubtitleForced: storedForced}, tracks, "eng")
	if got != "ger" || !isForced {
		t.Fatalf("stored forced selection resolved to %q, %v", got, isForced)
	}
	off := false
	if err := s.upsertTrackPrefs("series_track_prefs", "series_media_id", user, series, trackPrefRequest{SubtitleForced: &off}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT subtitle_forced FROM series_track_prefs WHERE user_id=$1 AND series_media_id=$2`, user, series).Scan(&storedForced); err != nil || storedForced {
		t.Fatalf("a standalone forced update was ignored: %v, %v", storedForced, err)
	}
	if err := s.upsertTrackPrefs("series_track_prefs", "series_media_id", user, series, trackPrefRequest{SubtitleForced: &forced}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT subtitle_forced FROM series_track_prefs WHERE user_id=$1 AND series_media_id=$2`, user, series).Scan(&storedForced); err != nil || !storedForced {
		t.Fatalf("a standalone forced update did not re-apply: %v, %v", storedForced, err)
	}
	for _, language := range []string{"", "inherit", "eng"} {
		if err := s.upsertTrackPrefs("series_track_prefs", "series_media_id", user, series, trackPrefRequest{SubtitleLanguage: &language}); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT subtitle_forced FROM series_track_prefs WHERE user_id=$1 AND series_media_id=$2`, user, series).Scan(&storedForced); err != nil || storedForced {
			t.Fatalf("%q retained forced intent: %v, %v", language, storedForced, err)
		}
	}
}

func newPrefsServer(t *testing.T) (*Server, *sql.DB, uuid.UUID) {
	t.Helper()
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)
	server := &Server{db: db, config: &config.Config{JWTSecret: "prefs-test"}, router: gin.New()}

	userID := uuid.New()
	name := "prefs-" + userID.String()
	if _, err := db.Exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		userID, name, name+"@example.test"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id = $1`, userID) })
	return server, db, userID
}

func newSeries(t *testing.T, db *sql.DB) uuid.UUID {
	t.Helper()
	libraryID, seriesID := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, $2, 'tv')`,
		libraryID, "prefs-"+libraryID.String()); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, $3, 'tv_series')`,
		seriesID, libraryID, "Prefs Series"); err != nil {
		t.Fatalf("insert media: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })
	return seriesID
}

func readSeriesPrefs(t *testing.T, db *sql.DB, userID, seriesID uuid.UUID) (sql.NullString, sql.NullString) {
	t.Helper()
	var audio, subtitle sql.NullString
	err := db.QueryRow(`SELECT audio_language, subtitle_language FROM series_track_prefs WHERE user_id = $1 AND series_media_id = $2`,
		userID, seriesID).Scan(&audio, &subtitle)
	if err != nil && err != sql.ErrNoRows {
		t.Fatalf("read prefs: %v", err)
	}
	return audio, subtitle
}

//go:fix inline

func TestSeriesTrackPrefsKeepWhatThisWriteOmits(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("eng"), SubtitleLanguage: new("pol")}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	audio, subtitle := readSeriesPrefs(t, db, userID, seriesID)
	if audio.String != "eng" || subtitle.String != "pol" {
		t.Fatalf("stored %q/%q, want eng/pol", audio.String, subtitle.String)
	}

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("ger")}); err != nil {
		t.Fatalf("second write: %v", err)
	}
	audio, subtitle = readSeriesPrefs(t, db, userID, seriesID)
	if audio.String != "ger" || subtitle.String != "pol" {
		t.Errorf("stored %q/%q, want ger/pol", audio.String, subtitle.String)
	}
}

func TestSeriesTrackPrefsStoreAnExplicitOff(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{SubtitleLanguage: new("")}); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, subtitle := readSeriesPrefs(t, db, userID, seriesID)
	if !subtitle.Valid || subtitle.String != "" {
		t.Fatalf("stored %#v, want a present empty string", subtitle)
	}

	// The resolver has to read that as off rather than as unset
	memory := &seriesTrackMemory{SubtitleLanguage: &subtitle.String}
	got, _ := resolveSubtitle(effectivePreferences{SubtitleLanguage: "pol"}, memory, subtitleTracks("pol"), "ger")
	if got != "" {
		t.Errorf("resolved %q, want the stored off to win", got)
	}
}

// Any ISO 639 spelling is stored as one, so the settings form shows a saved choice as the option it was
func TestTrackPrefsAreStoredCanonical(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("deu"), SubtitleLanguage: new("fra")}); err != nil {
		t.Fatalf("write: %v", err)
	}
	audio, subtitle := readSeriesPrefs(t, db, userID, seriesID)
	if audio.String != "ger" || subtitle.String != "fre" {
		t.Errorf("stored %q/%q, want ger/fre", audio.String, subtitle.String)
	}
}

// "original" is a preference, not a language, so folding must leave it alone
func TestCanonicalPreferenceKeepsOriginal(t *testing.T) {
	if got := canonicalPreference(originalAudioPreference); got != originalAudioPreference {
		t.Errorf("got %q, want it left intact", got)
	}
	if got := canonicalPreference("deu"); got != "ger" {
		t.Errorf("got %q, want ger", got)
	}
	if got := canonicalPreference(""); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestMediaLanguagesFoldSpellings(t *testing.T) {
	rows := []languageCount{
		{Language: "ger", Count: 71099},
		{Language: "eng", Count: 60696},
		{Language: "deu", Count: 345},
		{Language: "und", Count: 779},
	}
	got := foldLanguageCounts(rows)
	if len(got) != 2 {
		t.Fatalf("got %d languages, want 2: %+v", len(got), got)
	}
	if got[0].Language != "ger" || got[0].Count != 71444 {
		t.Errorf("got %+v, want ger with both spellings summed", got[0])
	}
	if got[1].Language != "eng" {
		t.Errorf("got %+v, want English second", got[1])
	}
}

func TestMediaLanguagesReorderAfterFolding(t *testing.T) {
	got := foldLanguageCounts([]languageCount{
		{Language: "eng", Count: 100},
		{Language: "ger", Count: 60},
		{Language: "deu", Count: 60},
	})
	if got[0].Language != "ger" || got[0].Count != 120 {
		t.Errorf("got %+v, want German first once its spellings are summed", got[0])
	}
}

func TestSeriesTrackPrefsCanBeReset(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("eng"), SubtitleLanguage: new("pol")}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{Reset: true}); err != nil {
		t.Fatalf("reset: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM series_track_prefs WHERE user_id = $1 AND series_media_id = $2`,
		userID, seriesID).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("%d rows left, want the series to follow the preferences again", count)
	}
}

// Going back to inherit for audio while keeping a subtitle override is the normal move
func TestTrackPrefsClearOneSideToInherit(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("eng"), SubtitleLanguage: new("pol")}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{AudioLanguage: new("")}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	audio, subtitle := readSeriesPrefs(t, db, userID, seriesID)
	if audio.Valid {
		t.Errorf("audio still %q, want cleared back to inherit", audio.String)
	}
	if !subtitle.Valid || subtitle.String != "pol" {
		t.Errorf("subtitle became %#v, want the stored pol untouched", subtitle)
	}
}

func TestSubtitleOverrideClearsWithTheInheritSentinel(t *testing.T) {
	server, db, userID := newPrefsServer(t)
	seriesID := newSeries(t, db)

	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{SubtitleLanguage: new("pol")}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := server.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID,
		trackPrefRequest{SubtitleLanguage: new("inherit")}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	_, subtitle := readSeriesPrefs(t, db, userID, seriesID)
	if subtitle.Valid {
		t.Errorf("subtitle still %#v, want cleared back to inherit", subtitle)
	}
}
