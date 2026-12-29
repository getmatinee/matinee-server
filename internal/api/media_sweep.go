// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Shared TMDB backfill sweep over pending media rows, the engine under the cast and certification sweeps

package api

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// The pendingSQL query selects id, media_type, tmdb_id and library_id as text, with no ordering or limit
type mediaSweep struct {
	pendingSQL string
	batch      int
	syncing    *atomic.Bool
	precheck   func() bool
	sync       func(ctx context.Context, id uuid.UUID, mediaType string, tmdbID int64, libraryID string) error
	onErr      func(id uuid.UUID, err error)
	doneLog    string
}

// Paced under TMDB rate limits, and failures pause briefly so persistent errors do not hammer TMDB
func (s *Server) sweepPendingMedia(cfg mediaSweep) int {
	if cfg.precheck != nil && !cfg.precheck() {
		return 0
	}
	ctx := s.bgCtx()
	libraries, err := s.db.QueryContext(ctx, `SELECT id, library_type, language, metadata_settings FROM libraries`)
	if err != nil {
		return 0
	}
	var allowed []uuid.UUID
	for libraries.Next() {
		var library models.Library
		var raw []byte
		if err := libraries.Scan(&library.ID, &library.LibraryType, &library.Language, &raw); err != nil {
			libraries.Close()
			return 0
		}
		library.MetadataSettings = parseMetadataSettings(raw)
		if metadataEnrichmentEnabled(&library, s.metadataSettingsForLibrary(&library)) {
			allowed = append(allowed, library.ID)
		}
	}
	err = libraries.Err()
	libraries.Close()
	if err != nil || len(allowed) == 0 {
		return 0
	}
	query := cfg.pendingSQL + ` AND m.library_id IN ` + database.In(2, len(allowed)) + ` ORDER BY m.created_at DESC, m.id LIMIT $1`
	rows, err := s.db.QueryContext(ctx, query, database.Expand([]any{cfg.batch}, allowed)...)
	if err != nil {
		return 0
	}
	type target struct {
		id        uuid.UUID
		mediaType string
		tmdbID    int64
		libraryID string
	}
	var targets []target
	for rows.Next() {
		var item target
		var lib sql.NullString
		if err := rows.Scan(&item.id, &item.mediaType, &item.tmdbID, &lib); err != nil {
			s.logDebug("media sweep: skipped a row that failed to scan: %v", err)
			continue
		}
		item.libraryID = lib.String
		targets = append(targets, item)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0
	}

	if len(targets) > 0 {
		cfg.syncing.Store(true)
		s.notifySchedules()
		defer func() {
			cfg.syncing.Store(false)
			s.notifySchedules()
		}()
	}

	processed := 0
	for _, item := range targets {
		if ctx.Err() != nil {
			break
		}
		delay := 300 * time.Millisecond
		if err := cfg.sync(ctx, item.id, item.mediaType, item.tmdbID, item.libraryID); err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, errEnrichmentDisabled) {
				continue
			}
			if cfg.onErr != nil {
				cfg.onErr(item.id, err)
			}
			delay = 2 * time.Second
		} else {
			processed++
		}
		// The schedule feed carries the running counts, and its broadcaster coalesces these to one frame a second
		s.notifySchedules()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	if processed > 0 {
		log.Printf(cfg.doneLog, processed)
	}
	return processed
}
