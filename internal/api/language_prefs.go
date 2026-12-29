// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Per-series choices and per-library overrides that outrank the account language preferences, plus the languages libraries contain

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/transcode"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Not the empty string, which already means an explicit off for subtitles
const inheritSentinel = "inherit"

// Absent fields keep the stored value, an empty subtitle is an explicit off, "inherit" clears a side and reset clears both
type trackPrefRequest struct {
	AudioLanguage    *string `json:"audio_language"`
	SubtitleLanguage *string `json:"subtitle_language"`
	SubtitleForced   *bool   `json:"subtitle_forced"`
	Reset            bool    `json:"reset"`
}

func (s *Server) putSeriesTrackPrefs(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	seriesID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid series id"})
		return
	}
	if !s.requestCanAccessMedia(c, seriesID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Series not found"})
		return
	}
	var req trackPrefRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.upsertTrackPrefs("series_track_prefs", "series_media_id", userID, seriesID, req); err != nil {
		s.logDebug("series track prefs write failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "saved"})
}

func (s *Server) putLibraryLanguagePrefs(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	libraryID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library id"})
		return
	}
	if !s.requestCanAccessLibrary(c, libraryID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}
	var req trackPrefRequest
	if !bindJSON(c, &req) {
		return
	}
	if err := s.upsertTrackPrefs("library_language_prefs", "library_id", userID, libraryID, req); err != nil {
		s.logDebug("library language prefs write failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "saved"})
}

func (s *Server) upsertTrackPrefs(table, keyColumn string, userID, targetID uuid.UUID, req trackPrefRequest) error {
	if req.Reset {
		_, err := s.db.Exec(`DELETE FROM `+table+` WHERE user_id = $1 AND `+keyColumn+` = $2`, userID, targetID)
		return err
	}
	// The merge happens in Go because absent, empty and "inherit" mean three different things
	var audio, subtitle sql.NullString
	var forced bool
	forcedColumn := "FALSE"
	if table == "series_track_prefs" {
		forcedColumn = "subtitle_forced"
	}
	err := s.db.QueryRow(`SELECT audio_language, subtitle_language, `+forcedColumn+` FROM `+table+` WHERE user_id = $1 AND `+keyColumn+` = $2`,
		userID, targetID).Scan(&audio, &subtitle, &forced)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if req.AudioLanguage != nil {
		canonical := canonicalPreference(*req.AudioLanguage)
		audio = sql.NullString{String: canonical, Valid: canonical != "" && canonical != inheritSentinel}
	}
	if req.SubtitleLanguage != nil && *req.SubtitleLanguage == inheritSentinel {
		subtitle = sql.NullString{}
		forced = false
	} else if req.SubtitleLanguage != nil {
		subtitle = sql.NullString{String: canonicalPreference(*req.SubtitleLanguage), Valid: true}
		forced = req.SubtitleForced != nil && *req.SubtitleForced && subtitle.String != ""
	} else if req.SubtitleForced != nil {
		// The forced flag follows the stored language when it arrives on its own
		forced = *req.SubtitleForced && subtitle.String != ""
	}
	columns, values, update := "", "", ""
	args := []any{userID, targetID, audio, subtitle, time.Now()}
	if table == "series_track_prefs" {
		columns, values, update = ", subtitle_forced", ", $6", ", subtitle_forced = $6"
		args = append(args, forced)
	}
	_, err = s.db.Exec(`
		INSERT INTO `+table+` (user_id, `+keyColumn+`, audio_language, subtitle_language, updated_at`+columns+`)
		VALUES ($1, $2, $3, $4, $5`+values+`)
		ON CONFLICT (user_id, `+keyColumn+`) DO UPDATE SET
			audio_language = $3,
			subtitle_language = $4,
			updated_at = $5`+update, args...)
	return err
}

type libraryLanguagePref struct {
	LibraryID        string  `json:"library_id"`
	AudioLanguage    *string `json:"audio_language"`
	SubtitleLanguage *string `json:"subtitle_language"`
}

func (s *Server) listLibraryLanguagePrefs(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	rows, err := s.db.Query(`
		SELECT library_id, audio_language, subtitle_language
		FROM library_language_prefs WHERE user_id = $1`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load overrides"})
		return
	}
	defer rows.Close()
	out := []libraryLanguagePref{}
	for rows.Next() {
		var pref libraryLanguagePref
		var audio, subtitle sql.NullString
		if err := rows.Scan(&pref.LibraryID, &audio, &subtitle); err != nil {
			s.logDebug("library language prefs: skipped a row that failed to scan: %v", err)
			continue
		}
		if audio.Valid {
			pref.AudioLanguage = &audio.String
		}
		if subtitle.Valid {
			pref.SubtitleLanguage = &subtitle.String
		}
		out = append(out, pref)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load overrides"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"overrides": out})
}

type languageCount struct {
	Language string `json:"language"`
	Count    int    `json:"count"`
}

// Most common first, so the preference pickers offer the languages of the household's own media
func (s *Server) listMediaLanguages(c *gin.Context) {
	audio, err := s.mediaLanguages(c, "media_audio_tracks")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load languages"})
		return
	}
	subtitle, err := s.mediaLanguages(c, "media_subtitle_tracks")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load languages"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"audio": audio, "subtitle": subtitle})
}

// Group-by over every track row, so memoized per user. It only changes when a scan adds media
func (s *Server) mediaLanguages(c *gin.Context, table string) ([]languageCount, error) {
	userID, _ := s.currentUserID(c)
	// Kids mode narrows the access predicate, so it has to key the cache entry
	key := fmt.Sprintf("%s:%s:%t:%t", table, userID, requestKidsModeActive(c), isAdminContext(c))
	if cached, ok := mediaLanguageCache.get(key); ok {
		return cached, nil
	}
	query := `
		SELECT t.language, COUNT(*) AS uses
		FROM ` + table + ` t
		JOIN media_files mf ON mf.id = t.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE t.language IS NOT NULL AND t.language <> '' AND t.language <> 'und'
		  AND mf.missing_since IS NULL`
	args := []any{}
	query, args = s.appendContentFilters(c, query, args, defaultMediaCols)
	query += ` GROUP BY t.language ORDER BY uses DESC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	raw := []languageCount{}
	for rows.Next() {
		var entry languageCount
		if err := rows.Scan(&entry.Language, &entry.Count); err != nil {
			s.logDebug("media languages: skipped a row that failed to scan: %v", err)
			continue
		}
		raw = append(raw, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := foldLanguageCounts(raw)
	mediaLanguageCache.put(key, out)
	return out, nil
}

// Libraries tag one language under both ISO 639-2 spellings such as ger and deu, so the counts are summed
func foldLanguageCounts(rows []languageCount) []languageCount {
	totals := map[string]int{}
	order := []string{}
	for _, entry := range rows {
		canonical := transcode.NormalizeLang(entry.Language)
		if canonical == "" {
			continue
		}
		if _, seen := totals[canonical]; !seen {
			order = append(order, canonical)
		}
		totals[canonical] += entry.Count
	}
	out := make([]languageCount, 0, len(order))
	for _, code := range order {
		out = append(out, languageCount{Language: code, Count: totals[code]})
	}
	// Folding can lift a language past one that outranked its largest spelling
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

var mediaLanguageCache = newLanguageCache(5 * time.Minute)

type languageCache struct {
	ttl     time.Duration
	entries map[string]languageCacheEntry
	mu      sync.Mutex
}

type languageCacheEntry struct {
	values  []languageCount
	expires time.Time
}

func newLanguageCache(ttl time.Duration) *languageCache {
	return &languageCache{ttl: ttl, entries: map[string]languageCacheEntry{}}
}

func (c *languageCache) get(key string) ([]languageCount, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expires) {
		return nil, false
	}
	return entry.values, true
}

func (c *languageCache) put(key string, values []languageCount) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = languageCacheEntry{values: values, expires: time.Now().Add(c.ttl)}
}
