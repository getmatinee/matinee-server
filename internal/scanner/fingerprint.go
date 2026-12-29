// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stores sampled file identities for rename recognition without rereading whole media files

package scanner

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

const fingerprintVersion = "v1:"
const fingerprintBlock = 64 << 10

type fileFingerprint struct {
	size, mtime int64
	value       string
}

// Hashes at most 192 KiB across the beginning, middle and end, so equal fingerprints only vouch for the sampled bytes
func fingerprintFile(ctx context.Context, path string) (fileFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return fileFingerprint{}, err
	}
	stat, err := os.Stat(path)
	if err != nil {
		return fileFingerprint{}, err
	}
	if !stat.Mode().IsRegular() || stat.Size() == 0 {
		return fileFingerprint{}, fmt.Errorf("not a nonempty regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return fileFingerprint{}, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return fileFingerprint{}, err
	}
	if !before.Mode().IsRegular() || before.Size() == 0 {
		return fileFingerprint{}, fmt.Errorf("not a nonempty regular file")
	}
	size := before.Size()
	offsets := []int64{0, (size - fingerprintBlock) / 2, size - fingerprintBlock}
	if size <= 3*fingerprintBlock {
		offsets = nil
		for offset := int64(0); offset < size; offset += fingerprintBlock {
			offsets = append(offsets, offset)
		}
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte(fingerprintVersion))
	var number [8]byte
	binary.LittleEndian.PutUint64(number[:], uint64(size))
	_, _ = hash.Write(number[:])
	buffer := make([]byte, fingerprintBlock)
	for _, offset := range offsets {
		if err := ctx.Err(); err != nil {
			return fileFingerprint{}, err
		}
		block := buffer[:min(int64(len(buffer)), size-offset)]
		if _, err := io.ReadFull(io.NewSectionReader(f, offset, int64(len(block))), block); err != nil {
			return fileFingerprint{}, err
		}
		binary.LittleEndian.PutUint64(number[:], uint64(offset))
		_, _ = hash.Write(number[:])
		_, _ = hash.Write(block)
	}
	after, err := os.Stat(path)
	if err != nil {
		return fileFingerprint{}, err
	}
	if !os.SameFile(before, after) || size != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return fileFingerprint{}, fmt.Errorf("file changed during fingerprinting")
	}
	if err := ctx.Err(); err != nil {
		return fileFingerprint{}, err
	}
	return fileFingerprint{size: size, mtime: before.ModTime().UnixNano(), value: fingerprintVersion + hex.EncodeToString(hash.Sum(nil))}, nil
}

// Receipts survive missing storage. Present files are sampled only when their size or nanosecond mtime changed
func (r *Scanner) rememberFileFingerprints(ctx context.Context, library *models.Library, logf jobLogger) error {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT mf.id, mf.file_path, mf.file_size, mf.mtime, fp.file_size, fp.mtime_ns, fp.fingerprint
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		LEFT JOIN media_file_fingerprints fp ON fp.media_file_id = mf.id
		WHERE m.library_id = $1 AND mf.missing_since IS NULL
	`, library.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type entry struct {
		id                             uuid.UUID
		path                           string
		size, mtime, oldSize, oldMtime sql.NullInt64
		value                          sql.NullString
		current                        fileFingerprint
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.path, &e.size, &e.mtime, &e.oldSize, &e.oldMtime, &e.value); err != nil {
			return err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var pending []entry
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		tx, err := r.deps.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, e := range pending {
			_, err := tx.ExecContext(ctx, `
			INSERT INTO media_file_fingerprints (media_file_id, file_size, mtime_ns, fingerprint)
			SELECT id, $2, $3, $4 FROM media_files
			WHERE id = $1 AND file_path = $5 AND file_size = $2 AND mtime = $6
			ON CONFLICT (media_file_id) DO UPDATE SET file_size = EXCLUDED.file_size, mtime_ns = EXCLUDED.mtime_ns, fingerprint = EXCLUDED.fingerprint
		`, e.id, e.current.size, e.current.mtime, e.current.value, e.path, e.mtime.Int64)
			if err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		pending = pending[:0]
		return nil
	}
	scope := scanScopeOf(ctx)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !scope.coversRel(e.path) {
			continue
		}
		path := mediapath.Resolve(r.deps.Config.MediaPath, e.path)
		stat, err := os.Stat(path)
		if err != nil || !e.size.Valid || !e.mtime.Valid || e.size.Int64 != stat.Size() || e.mtime.Int64 != stat.ModTime().Unix() {
			continue
		}
		if e.oldSize.Valid && e.oldMtime.Valid && e.oldSize.Int64 == stat.Size() && e.oldMtime.Int64 == stat.ModTime().UnixNano() && strings.HasPrefix(e.value.String, fingerprintVersion) {
			continue
		}
		fingerprint, err := fingerprintFile(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logf.Warnf("Could not fingerprint %s: %v", e.path, err)
			continue
		}
		if fingerprint.size != stat.Size() || fingerprint.mtime != stat.ModTime().UnixNano() {
			continue
		}
		e.current = fingerprint
		pending = append(pending, e)
		if len(pending) == 128 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}
