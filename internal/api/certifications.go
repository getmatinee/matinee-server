// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Age certifications from TMDB, stored on the media row so kids-mode filtering needs no remote call

package api

import (
	"context"
	"strconv"
	"sync/atomic"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

var certificationSyncing atomic.Bool

const certificationSweepBatch = 200

// Sweeps until a pass comes back short or the server stops
func (s *Server) runCertificationSync() {
	for s.bgCtx().Err() == nil && s.sweepMissingCertifications() >= certificationSweepBatch {
	}
	s.writeJobStamp("certification_sync")
}

const certificationPendingSQL = `
	SELECT m.id, m.media_type, m.tmdb_id, CAST(m.library_id AS TEXT)
	FROM media m
	WHERE m.tmdb_id IS NOT NULL
	  AND m.media_type IN ` + mediatype.VisualSQL + `
	  AND m.metadata_locked = FALSE
	  AND m.certification IS NULL
`

// Locked items keep the certification their owner chose, including a cleared one
const certificationWriteSQL = `
	UPDATE media SET certification = $2, certification_age = $3, updated_at = NOW()
	WHERE id = $1 AND metadata_locked = FALSE
`

func (s *Server) sweepMissingCertifications() int {
	return s.sweepPendingMedia(mediaSweep{
		pendingSQL: certificationPendingSQL,
		batch:      certificationSweepBatch,
		syncing:    &certificationSyncing,
		precheck: func() bool {
			return metadata.ProviderConfigured("tmdb", s.currentMetadataSettings().Providers)
		},
		sync:    s.syncMediaCertification,
		doneLog: "certifications: synced age certifications for %d media items",
	})
}

// No certification from TMDB writes an empty label and a NULL age, so the item counts as fetched
func (s *Server) syncMediaCertification(ctx context.Context, mediaID uuid.UUID, mediaType string, tmdbID int64, libraryID string) error {
	tmdb, settings, err := s.tmdbForMedia(ctx, libraryID)
	if err != nil {
		return err
	}

	idStr := strconv.FormatInt(tmdbID, 10)
	var certs map[string]string
	if mediatype.IsSeries(mediaType) {
		certs, err = tmdb.GetTVCertifications(idStr)
	} else {
		certs, err = tmdb.GetMovieCertifications(idStr)
	}
	if err != nil {
		return err
	}

	label, _ := metadata.PickCertification(certs, settings.CertificationCountry)
	var age any
	if a := metadata.CertificationAge(label); a != nil {
		age = *a
	}
	result, err := s.db.ExecContext(ctx, certificationWriteSQL, mediaID, label, age)
	if err != nil {
		return err
	}
	// Without the label in the sidecar the title would reach a new server without its age rating
	if written, _ := result.RowsAffected(); written > 0 && label != "" {
		s.rewriteNFOIfEnabled(mediaID, metadata.FillNFO)
	}
	return nil
}
