// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Library CRUD with content paths, scan and metadata jobs, recent media and the media-path directory picker

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type LibraryRequest struct {
	Name             string                          `json:"name"`
	LibraryType      string                          `json:"library_type"`
	Language         string                          `json:"language"`
	Paths            []string                        `json:"paths"`
	Scanner          string                          `json:"scanner"`
	AdvancedSettings map[string]any                  `json:"advanced_settings"`
	MetadataSettings *models.MetadataLibrarySettings `json:"metadata_settings"`
}

func (s *Server) listLibraries(c *gin.Context) {
	query := `
		SELECT ` + libraryColumns + `
		FROM libraries
	`
	var args []any
	userID, hasUser := s.currentUserID(c)
	if hasUser {
		query += " WHERE " + accessPredicate(c, mediaCols{Lib: "libraries.id"}, 1)
		args = append(args, userID)
	} else if !isAdminContext(c) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	query += " ORDER BY sort_order, created_at"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query libraries"})
		return
	}
	defer rows.Close()

	libraries := []models.Library{}
	for rows.Next() {
		lib, err := s.scanLibrary(rows)
		if err != nil {
			s.logDebug("libraries: skipped a row that failed to scan: %v", err)
			continue
		}
		lib.PluginActive = s.pluginFills(lib)
		if !isAdminContext(c) {
			hideLibrarySettings(lib)
		}
		libraries = append(libraries, *lib)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query libraries"})
		return
	}
	if isAdminContext(c) {
		if err := s.addLastScans(c.Request.Context(), libraries); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query libraries"})
			return
		}
	}

	c.JSON(http.StatusOK, libraries)
}

// Scans of single folders count too, since each of them leaves the library up to date. The files with problems come from the last scan that got to the end
func (s *Server) addLastScans(ctx context.Context, libraries []models.Library) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT library_id, status, completed_at, result FROM (
			SELECT library_id, status, completed_at, result, ROW_NUMBER() OVER (PARTITION BY library_id, status ORDER BY completed_at DESC) AS place
			FROM library_jobs WHERE job_type = 'scan' AND status IN ('completed', 'failed') AND completed_at IS NOT NULL
		) ended WHERE place = 1
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	index := make(map[uuid.UUID]*models.Library, len(libraries))
	for i := range libraries {
		index[libraries[i].ID] = &libraries[i]
	}
	for rows.Next() {
		var id uuid.UUID
		var scan models.LastScan
		var result []byte
		if err := rows.Scan(&id, &scan.Status, &scan.FinishedAt, &result); err != nil {
			return err
		}
		if len(result) > 0 {
			if err := json.Unmarshal(result, &scan.Result); err != nil {
				return err
			}
		}
		library, listed := index[id]
		if !listed {
			continue
		}
		if library.LastScan == nil || scan.FinishedAt.After(library.LastScan.FinishedAt) {
			library.LastScan = &scan
		}
		if scan.Status == "completed" && scan.Result != nil {
			library.FileProblems = &scan.Result.Problems
		}
	}
	return rows.Err()
}

func (s *Server) listFileProblems(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	problems, err := s.jobs.FileProblems(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list the files with problems"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"files": problems})
}

func (s *Server) getLibrary(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}

	lib, err := s.loadLibrary(id)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load library"})
		return
	}
	if !s.requestCanAccessLibrary(c, id) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}

	if !isAdminContext(c) {
		hideLibrarySettings(lib)
	}
	c.JSON(http.StatusOK, lib)
}

// Switches of a library that the clients of ordinary accounts act on
var viewerLibrarySettings = []string{"show_in_continue", "show_recently_added", "group_book_series"}

// Folders, provider choices and scan settings concern only who administers the server
func hideLibrarySettings(library *models.Library) {
	shown := map[string]any{}
	for _, key := range viewerLibrarySettings {
		if value, ok := library.AdvancedSettings[key]; ok {
			shown[key] = value
		}
	}
	library.AdvancedSettings = shown
	library.Paths = []models.LibraryPath{}
	library.Scanner, library.MetadataSettings, library.CreatedBy = "", nil, nil
}

func (s *Server) reorderLibraries(c *gin.Context) {
	var body struct {
		LibraryIDs []string `json:"library_ids"`
	}
	if !bindJSON(c, &body) {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not reorder libraries"})
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for i, idStr := range body.LibraryIDs {
		id, perr := uuid.Parse(idStr)
		if perr != nil {
			continue
		}
		if _, err := tx.Exec(`UPDATE libraries SET sort_order = $2, updated_at = NOW() WHERE id = $1`, id, i); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not reorder libraries"})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not reorder libraries"})
		return
	}
	committed = true
	s.reloadWatches()
	c.JSON(http.StatusOK, gin.H{"message": "Library order updated"})
}

func (s *Server) createLibrary(c *gin.Context) {
	var req LibraryRequest
	if !bindJSON(c, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Library name required"})
		return
	}

	libraryID := uuid.New()
	userID := uuid.Nil
	if idStr, ok := c.Get("user_id"); ok {
		if uid, err := uuid.Parse(idStr.(string)); err == nil {
			userID = uid
		}
	}

	if req.Language == "" {
		req.Language = "en-US"
	}
	if strings.TrimSpace(req.LibraryType) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "library_type required"})
		return
	}
	if !slices.Contains(mediatype.LibraryTypes(), req.LibraryType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unknown library_type"})
		return
	}
	if req.Scanner == "" {
		req.Scanner = "matinee-default"
	}

	req.Paths = s.distinctPaths(req.Paths)
	if missing := s.missingFolder(nil, req.Paths); missing != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("The folder %s does not exist", missing)})
		return
	}
	if msg, err := s.libraryPathConflict(libraryID, req.Paths); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check the library folders"})
		return
	} else if msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	advancedJSON := mapToJSON(req.AdvancedSettings)
	metadataJSON := metadataSettingsToJSON(req.MetadataSettings)

	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create library"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`
		INSERT INTO libraries (id, name, library_type, language, scanner, advanced_settings, metadata_settings, created_by, sort_order)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8, (SELECT COALESCE(MAX(sort_order), 0) + 1 FROM libraries))
	`, libraryID, req.Name, req.LibraryType, req.Language, req.Scanner, advancedJSON, metadataJSON, nullableUUID(userID))

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create library"})
		return
	}

	if req.Paths != nil {
		if err := replaceLibraryPaths(tx, libraryID, req.Paths); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save paths"})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create library"})
		return
	}

	s.reloadWatches()
	lib, _ := s.loadLibrary(libraryID)
	c.JSON(http.StatusCreated, lib)
}

func (s *Server) updateLibrary(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}

	var req LibraryRequest
	if !bindJSON(c, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Library name required"})
		return
	}

	if req.Language == "" {
		req.Language = "en-US"
	}
	if req.Scanner == "" {
		req.Scanner = "matinee-default"
	}

	old, err := s.loadLibrary(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}
	// The plugin names the library and says what is in it
	if old.PluginID != "" {
		req.Name, req.Paths, req.Scanner, req.MetadataSettings = old.Name, nil, old.Scanner, old.MetadataSettings
	}
	if t := strings.TrimSpace(req.LibraryType); t != "" && !strings.EqualFold(t, old.LibraryType) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "library_type cannot be changed"})
		return
	}
	req.Paths = s.distinctPaths(req.Paths)
	if missing := s.missingFolder(old.Paths, req.Paths); missing != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("The folder %s does not exist", missing)})
		return
	}
	if msg, err := s.libraryPathConflict(id, req.Paths); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check the library folders"})
		return
	} else if msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	advancedJSON := mapToJSON(req.AdvancedSettings)
	metadataJSON := metadataSettingsToJSON(req.MetadataSettings)

	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update library"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`
		UPDATE libraries SET name = $1, language = $2, scanner = $3,
		advanced_settings = $4, metadata_settings = $5, updated_at = CURRENT_TIMESTAMP
		WHERE id = $6
	`, req.Name, req.Language, req.Scanner, advancedJSON, metadataJSON, id)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update library"})
		return
	}

	if req.Paths != nil {
		if err := replaceLibraryPaths(tx, id, req.Paths); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save paths"})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update library"})
		return
	}
	if req.Paths != nil && s.pathRemoved(old.Paths, req.Paths) {
		s.cancelLibraryJobs(id)
	}

	if libraryTrickplayEnabled(old.LibraryType, old.AdvancedSettings) && !libraryTrickplayEnabled(old.LibraryType, req.AdvancedSettings) {
		s.startBackground(func() { s.removeLibraryTrickplay(id) })
	}

	scannerChanged := old.Scanner != req.Scanner
	pathsChanged := req.Paths != nil && !s.samePathSet(old.Paths, req.Paths)
	if scannerChanged || pathsChanged {
		if _, _, err := s.jobs.EnqueueScan(s.bgCtx(), id, scanner.ScanRequest{Source: "library_update"}); err != nil {
			s.logDebug("updateLibrary: failed to enqueue scan for %s: %v", id, err)
		}
	}

	s.reloadWatches()
	lib, _ := s.loadLibrary(id)
	c.JSON(http.StatusOK, lib)
}

// Folders under their full path, so "movies", "/movies/" and the path below the media root count as the same one
func (s *Server) pathSet(paths []string) map[string]struct{} {
	set := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if trimmed := strings.TrimSpace(path); trimmed != "" {
			set[mediapath.Resolve(s.config.MediaPath, trimmed)] = struct{}{}
		}
	}
	return set
}

// Keeps nil apart from empty, since a request without folders leaves the stored ones alone
func (s *Server) distinctPaths(paths []string) []string {
	if paths == nil {
		return nil
	}
	seen := map[string]bool{}
	distinct := []string{}
	for _, path := range paths {
		trimmed := strings.TrimSpace(path)
		full := mediapath.Resolve(s.config.MediaPath, trimmed)
		if trimmed == "" || seen[full] {
			continue
		}
		seen[full] = true
		distinct = append(distinct, trimmed)
	}
	return distinct
}

func (s *Server) storedPathSet(paths []models.LibraryPath) map[string]struct{} {
	plain := make([]string, len(paths))
	for i, p := range paths {
		plain[i] = p.Path
	}
	return s.pathSet(plain)
}

func (s *Server) samePathSet(old []models.LibraryPath, next []string) bool {
	return maps.Equal(s.storedPathSet(old), s.pathSet(next))
}

func (s *Server) pathRemoved(old []models.LibraryPath, next []string) bool {
	nextSet := s.pathSet(next)
	for p := range s.storedPathSet(old) {
		if _, ok := nextSet[p]; !ok {
			return true
		}
	}
	return false
}

func (s *Server) deleteLibrary(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}

	library, err := s.loadLibrary(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete library"})
		return
	}
	// The plugin would create it again the next time it starts
	if err == nil && s.pluginFills(library) {
		c.JSON(http.StatusConflict, gin.H{"error": "This library belongs to a plugin. Remove it in the settings of the plugin"})
		return
	}
	if err := s.removeLibrary(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete library"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Library deleted"})
}

func (s *Server) pluginFills(library *models.Library) bool {
	return library.PluginID != "" && s.plugins.FillsLibrary(library.PluginID, library.PluginKey)
}

func (s *Server) removeLibrary(id uuid.UUID) error {
	fileIDs, err := s.queryFileIDs(libraryFileIDsSQL, id)
	if err != nil {
		s.logDebug("library delete: file ids could not be read, maintenance removes the artifacts later: %v", err)
	}
	s.cancelLibraryJobs(id)
	if err := s.deleteLibraryRows(id); err != nil {
		return err
	}
	s.startBackground(func() {
		s.removeFileArtifacts(fileIDs)
		if err := remotemedia.RemoveLibrary(id.String()); err != nil {
			s.logDebug("library delete: the pointers of %s stay: %v", id, err)
		}
	})
	s.reloadWatches()
	return nil
}

// PostgreSQL refuses to delete a file while an episode points at it, so the series go before the library takes its files along
func (s *Server) deleteLibraryRows(id uuid.UUID) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, query := range []string{
		`DELETE FROM tv_series WHERE media_id IN (SELECT id FROM media WHERE library_id = $1)`,
		`DELETE FROM libraries WHERE id = $1`,
	} {
		if _, err := tx.Exec(query, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Running jobs loaded the library once and keep walking its old folders until told to stop
func (s *Server) cancelLibraryJobs(libraryID uuid.UUID) {
	if s.jobs == nil {
		return
	}
	rows, err := s.db.Query(`SELECT id FROM library_jobs WHERE library_id = $1 AND status = 'running'`, libraryID)
	if err != nil {
		s.logDebug("library jobs of %s not cancelled: %v", libraryID, err)
		return
	}
	var running []uuid.UUID
	err = scanRows(rows, func(rows *sql.Rows) error {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		running = append(running, id)
		return nil
	})
	if err != nil {
		s.logDebug("library jobs of %s not cancelled: %v", libraryID, err)
	}
	for _, id := range running {
		s.jobs.CancelJob(id)
	}
}

const libraryFileIDsSQL = `SELECT mf.id FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE m.library_id = $1`

// Switched-off libraries stop being served at once, and their sets go with them
func (s *Server) removeLibraryTrickplay(libraryID uuid.UUID) {
	fileIDs, err := s.queryFileIDs(libraryFileIDsSQL, libraryID)
	if err != nil {
		s.sweepLogf("warn", "Trickplay: previews of a switched-off library stay until maintenance, its files could not be read: %v", err)
		return
	}
	if removed := s.removeTrickplaySets(fileIDs); removed > 0 {
		s.sweepLogf("info", "Trickplay: removed %d preview sets of a library switched off", removed)
	}
}

// The first folder in next that is new and not there. One the library already has stays, since its storage may only be offline
func (s *Server) missingFolder(old []models.LibraryPath, next []string) string {
	known := s.storedPathSet(old)
	for _, path := range next {
		full := mediapath.Resolve(s.config.MediaPath, path)
		if _, ok := known[full]; ok {
			continue
		}
		if info, err := os.Stat(full); err != nil || !info.IsDir() {
			return path
		}
	}
	return ""
}

// Nested or equal paths are refused, since media_files keys on the file path alone and two libraries would claim the same files
func (s *Server) libraryPathConflict(libraryID uuid.UUID, paths []string) (string, error) {
	if len(paths) == 0 {
		return "", nil
	}
	rows, err := s.db.Query(`
		SELECT lp.path, l.name FROM library_paths lp
		JOIN libraries l ON l.id = lp.library_id
		WHERE lp.library_id <> $1
	`, libraryID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type taken struct {
		path, library string
	}
	var others []taken
	for rows.Next() {
		var t taken
		if err := rows.Scan(&t.path, &t.library); err != nil {
			return "", err
		}
		others = append(others, t)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	for _, path := range paths {
		wanted := mediapath.Resolve(s.config.MediaPath, path)
		for _, other := range others {
			existing := mediapath.Resolve(s.config.MediaPath, other.path)
			if wanted == existing || mediapath.Within(existing, wanted) || mediapath.Within(wanted, existing) {
				return fmt.Sprintf("path %s overlaps with %s in library %s. A folder can belong to one library only", path, other.path, other.library), nil
			}
		}
	}
	return "", nil
}

func replaceLibraryPaths(tx *sql.Tx, libraryID uuid.UUID, paths []string) error {
	if _, err := tx.Exec("DELETE FROM library_paths WHERE library_id = $1", libraryID); err != nil {
		return err
	}
	for priority, path := range paths {
		if _, err := tx.Exec("INSERT INTO library_paths (id, library_id, path, priority) VALUES ($1,$2,$3,$4)", uuid.New(), libraryID, path, priority); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) enqueueLibraryScan(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}

	jobID, added, err := s.jobs.EnqueueScan(c.Request.Context(), id, scanner.ScanRequest{Source: "user"})
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue scan"})
		return
	}
	if !added {
		c.JSON(http.StatusAccepted, gin.H{
			"message":        "Scan already queued",
			"job_id":         jobID,
			"already_queued": true,
		})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{"message": "Scan queued", "job_id": jobID})
}

func (s *Server) refreshLibraryMetadata(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}

	var body struct {
		Mode       string `json:"mode"`
		Reidentify bool   `json:"reidentify"`
	}
	if c.Request.ContentLength > 0 && !bindJSON(c, &body) {
		return
	}
	if body.Mode == "" {
		body.Mode = "refresh"
	}
	if body.Mode != "refresh" && body.Mode != "reset" && body.Mode != "nfo" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid mode"})
		return
	}
	if body.Mode != "reset" && body.Reidentify {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Re-identify requires reset mode"})
		return
	}
	if body.Mode == "nfo" {
		library, err := s.loadLibrary(id)
		if err == nil && !s.metadataSettingsForLibrary(library).WriteNFO {
			c.JSON(http.StatusBadRequest, gin.H{"error": "This library does not save NFO files"})
			return
		}
	}

	var libraryType string
	err = s.db.QueryRow("SELECT library_type FROM libraries WHERE id = $1", id).Scan(&libraryType)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load library"})
		return
	}

	var existing uuid.UUID
	err = s.db.QueryRow(`
		SELECT id FROM library_jobs
		WHERE library_id = $1 AND job_type = 'metadata_refresh' AND status IN ('pending', 'running')
		LIMIT 1
	`, id).Scan(&existing)
	if err != nil && err != sql.ErrNoRows {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check existing jobs"})
		return
	}
	if err == nil {
		c.JSON(http.StatusAccepted, gin.H{
			"message":        "Metadata refresh already queued",
			"job_id":         existing,
			"already_queued": true,
		})
		return
	}

	payload, err := json.Marshal(map[string]any{"mode": body.Mode, "reidentify": body.Reidentify, "source": "user"})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue metadata refresh"})
		return
	}

	// The guarded insert closes the race the courtesy check above leaves open between two near-simultaneous requests
	jobID := uuid.New()
	_, err = s.db.Exec(`
		INSERT INTO library_jobs (id, library_id, job_type, status, payload)
		SELECT $1, $2, 'metadata_refresh', 'pending', $3
		WHERE NOT EXISTS (
			SELECT 1 FROM library_jobs
			WHERE library_id = $2 AND job_type = 'metadata_refresh' AND status IN ('pending', 'running')
		)
	`, jobID, id, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not queue metadata refresh"})
		return
	}
	s.broadcastJobByID(jobID)

	c.JSON(http.StatusAccepted, gin.H{"message": "Metadata refresh queued", "job_id": jobID})
}

func (s *Server) getLibraryRecentMedia(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if !s.requestCanAccessLibrary(c, id) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Library not found"})
		return
	}

	scope, args := s.titleScope(c, "m.library_id = $1", []any{id}, nil)
	mediaList, err := s.queryTitles("SELECT "+mediaSelectColumns+scope+fmt.Sprintf(" ORDER BY %s DESC, m.id LIMIT $%d", sortExpr("created_at"), len(args)+1), append(args, limit))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"media": mediaList,
	})
}

func (s *Server) getLibraryJob(c *gin.Context) {
	libraryID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	jobID, err := uuid.Parse(c.Param("jobId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid job ID"})
		return
	}

	var logs sql.NullString
	job, err := scanner.ScanJob(s.db.QueryRow(`SELECT `+scanner.JobColumns+`, j.logs FROM `+scanner.JobTables+`
		WHERE j.id = $1 AND j.library_id = $2`, jobID, libraryID), &logs)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load job"})
		return
	}

	if logs.Valid {
		job.Logs = &logs.String
	}
	c.JSON(http.StatusOK, s.withLiveJobLog(job))
}

// Answers 202, since the job marks itself cancelled once stopped and the panel learns that from the jobs socket
func (s *Server) cancelLibraryJob(c *gin.Context) {
	libraryID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library ID"})
		return
	}
	jobID, err := uuid.Parse(c.Param("jobId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid job ID"})
		return
	}
	var status string
	err = s.db.QueryRow(`SELECT status FROM library_jobs WHERE id = $1 AND library_id = $2`, jobID, libraryID).Scan(&status)
	if err == nil && status == "pending" && s.jobs != nil && s.jobs.CancelPendingJob(c.Request.Context(), jobID) {
		c.JSON(http.StatusAccepted, gin.H{"status": "cancelled"})
		return
	}
	if err != nil || (status != "running" && status != "pending") || s.jobs == nil || !s.jobs.CancelJob(jobID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Job is not running"})
		return
	}
	_, _ = s.db.Exec(`UPDATE library_jobs SET current_item = 'Cancelling...', updated_at = NOW() WHERE id = $1`, jobID)
	s.broadcastJobByID(jobID)
	c.JSON(http.StatusAccepted, gin.H{"status": "cancelling"})
}

func (s *Server) listAllJobs(c *gin.Context) {
	status := c.Query("status")
	limit := 20
	if limitParam := c.Query("limit"); limitParam != "" {
		if parsed, err := strconv.Atoi(limitParam); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	jobs, err := s.fetchAllJobs(limit, status)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load jobs"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"jobs": jobs})
}

// No provider knows the titles a plugin fills in, and their files carry ids instead of names
const inPluginLibrarySQL = `EXISTS (SELECT 1 FROM libraries pl WHERE pl.id = m.library_id AND pl.plugin_id IS NOT NULL)`

const libraryColumns = `id, name, library_type, language, scanner, advanced_settings, metadata_settings,
		COALESCE(plugin_id, ''), COALESCE(plugin_key, ''), square_posters, created_by, created_at, updated_at`

func (s *Server) scanLibrary(row interface{ Scan(...any) error }) (*models.Library, error) {
	var lib models.Library
	var advancedSettings, metadataSettings []byte
	if err := row.Scan(
		&lib.ID, &lib.Name, &lib.LibraryType, &lib.Language, &lib.Scanner, &advancedSettings, &metadataSettings,
		&lib.PluginID, &lib.PluginKey, &lib.SquarePosters, &lib.CreatedBy, &lib.CreatedAt, &lib.UpdatedAt,
	); err != nil {
		return nil, err
	}
	lib.AdvancedSettings = settingsval.JSONMap(advancedSettings)
	lib.MetadataSettings = parseMetadataSettings(metadataSettings)
	lib.Paths = s.fetchLibraryPaths(lib.ID)
	return &lib, nil
}

func (s *Server) loadLibrary(id uuid.UUID) (*models.Library, error) {
	return s.scanLibrary(s.db.QueryRow(`SELECT `+libraryColumns+` FROM libraries WHERE id = $1`, id))
}

func (s *Server) fetchLibraryPaths(id uuid.UUID) []models.LibraryPath {
	rows, err := s.db.Query(`
		SELECT id, library_id, path, priority, created_at
		FROM library_paths
		WHERE library_id = $1 ORDER BY priority, created_at
	`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()

	paths := []models.LibraryPath{}
	for rows.Next() {
		var lp models.LibraryPath
		if err := rows.Scan(&lp.ID, &lp.LibraryID, &lp.Path, &lp.Priority, &lp.CreatedAt); err != nil {
			s.logDebug("library paths: skipped a row that failed to scan: %v", err)
			continue
		}
		paths = append(paths, lp)
	}
	if rows.Err() != nil {
		return nil
	}
	return paths
}

func mapToJSON(data map[string]any) []byte {
	if data == nil {
		return []byte("{}")
	}
	bytes, err := json.Marshal(data)
	if err != nil {
		return []byte("{}")
	}
	return bytes
}

func nullableUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

func parseMetadataSettings(data []byte) *models.MetadataLibrarySettings {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	var settings models.MetadataLibrarySettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil
	}
	return &settings
}

func metadataSettingsToJSON(settings *models.MetadataLibrarySettings) []byte {
	if settings == nil {
		return []byte("{}")
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return []byte("{}")
	}
	return data
}
