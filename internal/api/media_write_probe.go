// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Alerts an admin when metadata is set to be saved beside media that cannot be written, as on a read-only mount

package api

import (
	"context"
	"database/sql"
	"time"

	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

// Hanging shares must not hold the settings page, and the alert still follows when the probe ends
const mediaWriteProbeWait = 3 * time.Second

func writesBesideMedia(settings models.MetadataSettings) bool {
	return settings.StoreMode == "local" || settings.WriteNFO
}

// Each unwritable root raises an admin alert
func (s *Server) unwritableLibraryRoots(ctx context.Context) ([]string, error) {
	type root struct {
		library uuid.UUID
		path    string
	}
	rows, err := s.db.QueryContext(ctx, `SELECT library_id, path FROM library_paths ORDER BY path`)
	if err != nil {
		return nil, err
	}
	var roots []root
	err = scanRows(rows, func(rows *sql.Rows) error {
		var r root
		if err := rows.Scan(&r.library, &r.path); err != nil {
			return err
		}
		roots = append(roots, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var unwritable []string
	for _, r := range roots {
		if ctx.Err() != nil {
			return unwritable, ctx.Err()
		}
		if !writesBesideMedia(s.metadataSettingsForLibraryID(r.library)) {
			continue
		}
		full := mediapath.Resolve(s.config.MediaPath, r.path)
		if err := fsdiag.WritableDir(full); err != nil {
			message, code, params := fsdiag.WriteAlert("save metadata beside media in", full, err)
			s.alertCoded("error", message, code, params)
			unwritable = append(unwritable, full)
		}
	}
	return unwritable, nil
}

// Probes that outlast the wait report nothing here
func (s *Server) probeMediaWrites() []string {
	found := make(chan []string, 1)
	if !s.startBackground(func() {
		roots, err := s.unwritableLibraryRoots(s.bgCtx())
		if err != nil {
			s.logDebug("media write probe: %v", err)
		}
		found <- roots
	}) {
		return nil
	}
	select {
	case roots := <-found:
		return roots
	case <-time.After(mediaWriteProbeWait):
		return nil
	}
}
