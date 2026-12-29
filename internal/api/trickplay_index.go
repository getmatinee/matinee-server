// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The index of published preview sets, which measures the cache, enforces its cap and keeps library preview counters current

package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

// Rows per statement when the index changes in bulk, well under the placeholder limit of both engines
const trickplayIndexBatch = 500

func (s *Server) recordTrickplaySet(fileID uuid.UUID, bytes int64) {
	if err := s.writeTrickplaySet(s.bgCtx(), fileID, bytes); err != nil {
		s.sweepLogf("warn", "Trickplay: a published set is missing from the index until maintenance: %v", err)
	}
	s.enforceTrickplayCap()
}

// Two runs publishing the same file at once would both see no row and both count the set
func (s *Server) writeTrickplaySet(ctx context.Context, fileID uuid.UUID, bytes int64) error {
	s.trickplayIndexMu.Lock()
	defer s.trickplayIndexMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var previous int64
	added := 0
	err = tx.QueryRowContext(ctx, `SELECT bytes FROM trickplay_sets WHERE media_file_id = $1`, fileID).Scan(&previous)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		added = 1
	case err != nil:
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, $2, NOW())
		ON CONFLICT (media_file_id) DO UPDATE SET bytes = excluded.bytes, published_at = excluded.published_at`,
		fileID, bytes); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE library_stats SET trickplay_ready = trickplay_ready + $1, trickplay_bytes = trickplay_bytes + $2
		WHERE library_id = (SELECT m.library_id FROM media_files mf JOIN media m ON m.id = mf.media_id WHERE mf.id = $3)`,
		added, bytes-previous, fileID); err != nil {
		return err
	}
	return tx.Commit()
}

// Returns how many rows went. Rows published after before stay, since they belong to a run that finished meanwhile
func (s *Server) forgetTrickplaySets(ctx context.Context, fileIDs []string, before time.Time) (int, error) {
	forgotten := 0
	for start := 0; start < len(fileIDs); start += trickplayIndexBatch {
		batch := fileIDs[start:min(start+trickplayIndexBatch, len(fileIDs))]
		n, err := s.forgetTrickplayBatch(ctx, batch, before)
		if err != nil {
			return forgotten, err
		}
		forgotten += n
	}
	return forgotten, nil
}

func (s *Server) forgetTrickplayBatch(ctx context.Context, fileIDs []string, before time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	args := database.Expand([]any{before}, fileIDs)
	in := database.In(2, len(fileIDs))

	rows, err := tx.QueryContext(ctx, `
		SELECT m.library_id, COUNT(*), COALESCE(SUM(ts.bytes), 0)
		FROM trickplay_sets ts
		JOIN media_files mf ON mf.id = ts.media_file_id
		JOIN media m ON m.id = mf.media_id
		WHERE ts.published_at <= $1 AND ts.media_file_id IN `+in+`
		GROUP BY m.library_id`, args...)
	if err != nil {
		return 0, err
	}
	type share struct {
		library uuid.UUID
		sets    int
		bytes   int64
	}
	var shares []share
	err = scanRows(rows, func(rows *sql.Rows) error {
		var sh share
		if err := rows.Scan(&sh.library, &sh.sets, &sh.bytes); err != nil {
			return err
		}
		shares = append(shares, sh)
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, sh := range shares {
		if _, err := tx.ExecContext(ctx, `
			UPDATE library_stats
			SET trickplay_ready = GREATEST(trickplay_ready - $1, 0), trickplay_bytes = GREATEST(trickplay_bytes - $2, 0)
			WHERE library_id = $3`, sh.sets, sh.bytes, sh.library); err != nil {
			return 0, err
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM trickplay_sets WHERE published_at <= $1 AND media_file_id IN `+in, args...)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(removed), tx.Commit()
}

func (s *Server) removeTrickplaySets(fileIDs []string) int {
	before := time.Now()
	gone := transcode.RemoveTrickplaySets(s.trickplayBaseDir(), fileIDs)
	forgotten, err := s.forgetTrickplaySets(s.bgCtx(), gone, before)
	if err != nil {
		s.sweepLogf("warn", "Trickplay: removed sets stay in the index until maintenance: %v", err)
	}
	return forgotten
}

func (s *Server) trickplayCacheBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM trickplay_sets`).Scan(&total)
	return total, err
}

// Oldest first, and a set being generated again keeps its directory and row so the next enforcement weighs it again
func (s *Server) enforceTrickplayCap() {
	maxBytes := s.trickplayCacheMaxBytes()
	if maxBytes <= 0 {
		return
	}
	s.trickplayCapMu.Lock()
	defer s.trickplayCapMu.Unlock()
	ctx := s.bgCtx()
	total, err := s.trickplayCacheBytes(ctx)
	if err != nil || total <= maxBytes {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT media_file_id, bytes FROM trickplay_sets ORDER BY published_at`)
	if err != nil {
		s.sweepLogf("warn", "Trickplay: the cache cap was not enforced: %v", err)
		return
	}
	var oldest []string
	excess := total - maxBytes
	err = scanRows(rows, func(rows *sql.Rows) error {
		if excess <= 0 {
			return nil
		}
		var fileID uuid.UUID
		var bytes int64
		if err := rows.Scan(&fileID, &bytes); err != nil {
			return err
		}
		oldest = append(oldest, fileID.String())
		excess -= bytes
		return nil
	})
	if err != nil {
		s.sweepLogf("warn", "Trickplay: the cache cap was not enforced: %v", err)
		return
	}
	if removed := s.removeTrickplaySets(oldest); removed > 0 {
		s.sweepLogf("info", "Trickplay: removed %d preview sets to stay under the cache cap", removed)
	}
}

func (s *Server) ensureTrickplayIndex() {
	s.trickplayIndexOnce.Do(s.reconcileTrickplayIndex)
}

// Only a published set without an index row is walked, so once all are indexed this is a listing and one stat per set
func (s *Server) reconcileTrickplayIndex() {
	s.trickplayIndexMu.Lock()
	defer s.trickplayIndexMu.Unlock()
	ctx := s.bgCtx()
	started := time.Now()

	known := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT media_file_id FROM trickplay_sets`)
	if err == nil {
		err = scanRows(rows, func(rows *sql.Rows) error {
			var fileID uuid.UUID
			if err := rows.Scan(&fileID); err != nil {
				return err
			}
			known[fileID.String()] = true
			return nil
		})
	}
	if err != nil {
		s.sweepLogf("warn", "Trickplay index: not reconciled, the index could not be read: %v", err)
		return
	}
	found, published, err := transcode.TrickplayInventory(s.trickplayBaseDir(), func(fileID string) bool { return known[fileID] })
	if err != nil {
		s.sweepLogf("warn", "Trickplay index: not reconciled, the cache could not be listed: %v", err)
		return
	}

	added, err := s.insertTrickplaySets(ctx, found)
	if err != nil {
		s.sweepLogf("warn", "Trickplay index: %d sets indexed before a write failed: %v", added, err)
		return
	}
	var gone []string
	for fileID := range known {
		if !published[fileID] {
			gone = append(gone, fileID)
		}
	}
	forgotten, err := s.forgetTrickplaySets(ctx, gone, started)
	if err != nil {
		s.sweepLogf("warn", "Trickplay index: sets gone from disk could not be dropped: %v", err)
		return
	}
	if added > 0 || forgotten > 0 {
		s.sweepLogf("info", "Trickplay index: %d sets indexed and %d dropped in %s", added, forgotten, time.Since(started).Round(time.Millisecond))
	}
	s.enforceTrickplayCap()
	if err := s.refreshLibraryStats(ctx, nil); err != nil {
		s.sweepLogf("warn", "Trickplay index: library counts not refreshed: %v", err)
	}
}

// Directories whose name is not a file id belong to nobody the index can count, so the cleanup takes them
func (s *Server) insertTrickplaySets(ctx context.Context, sets []transcode.TrickplaySetOnDisk) (int, error) {
	added := 0
	for start := 0; start < len(sets); start += trickplayIndexBatch {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return added, err
		}
		inserted := 0
		for _, set := range sets[start:min(start+trickplayIndexBatch, len(sets))] {
			fileID, err := uuid.Parse(set.FileID)
			if err != nil {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO trickplay_sets (media_file_id, bytes, published_at) VALUES ($1, $2, $3)
				ON CONFLICT (media_file_id) DO NOTHING`, fileID, set.Bytes, set.PublishedAt); err != nil {
				_ = tx.Rollback()
				return added, err
			}
			inserted++
		}
		if err := tx.Commit(); err != nil {
			return added, err
		}
		added += inserted
	}
	return added, nil
}
