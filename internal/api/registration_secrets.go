// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One-time registration secrets, covering generation, listing, and consumption

package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/secret"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type registrationSecretRow struct {
	ID        uuid.UUID `json:"id"`
	Secret    string    `json:"secret"`
	CreatedAt time.Time `json:"created_at"`
}

func hashRegistrationSecret(plain string) string {
	normalized := strings.ToUpper(strings.TrimSpace(plain))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func randomSecretSegment(length int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}

func (s *Server) generateRegistrationSecretValue() (string, error) {
	a, err := randomSecretSegment(4)
	if err != nil {
		return "", err
	}
	b, err := randomSecretSegment(4)
	if err != nil {
		return "", err
	}
	c, err := randomSecretSegment(4)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{a, b, c}, "-"), nil
}

func (s *Server) insertRegistrationSecret(plain string) (uuid.UUID, error) {
	encrypted, err := secret.Seal(plain, s.config.JWTSecret)
	if err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	_, err = s.db.Exec(`
		INSERT INTO registration_secrets (id, secret_hash, secret_encrypted)
		VALUES ($1, $2, $3)
	`, id, hashRegistrationSecret(plain), encrypted)
	return id, err
}

func (s *Server) generateRegistrationSecret() (registrationSecretRow, error) {
	plain, err := s.generateRegistrationSecretValue()
	if err != nil {
		return registrationSecretRow{}, err
	}
	id, err := s.insertRegistrationSecret(plain)
	if err != nil {
		return registrationSecretRow{}, err
	}
	return registrationSecretRow{ID: id, Secret: plain, CreatedAt: time.Now()}, nil
}

func (s *Server) countUnusedRegistrationSecrets() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM registration_secrets WHERE used_at IS NULL`).Scan(&count)
	return count, err
}

func (s *Server) ensureUnusedRegistrationSecret() error {
	settings := s.currentServerSettings()
	if !settings.AllowSelfRegistration || !settings.RequireRegistrationSecret {
		return nil
	}
	count, err := s.countUnusedRegistrationSecrets()
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	_, err = s.generateRegistrationSecret()
	return err
}

func (s *Server) listUnusedRegistrationSecrets() ([]registrationSecretRow, error) {
	rows, err := s.db.Query(`
		SELECT id, secret_encrypted, created_at
		FROM registration_secrets
		WHERE used_at IS NULL
		ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []registrationSecretRow
	for rows.Next() {
		var row registrationSecretRow
		var encrypted string
		if err := rows.Scan(&row.ID, &encrypted, &row.CreatedAt); err != nil {
			return nil, err
		}
		plain, err := secret.Open(encrypted, s.config.JWTSecret)
		if err != nil {
			// Secrets encrypted under another key are skipped so the page still loads and new secrets can be generated
			s.logDebug("skipping undecryptable registration secret %s: %v", row.ID, err)
			continue
		}
		row.Secret = plain
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Server) findUnusedRegistrationSecretID(plain string) (uuid.UUID, error) {
	target := hashRegistrationSecret(plain)
	rows, err := s.db.Query(`
		SELECT id, secret_hash FROM registration_secrets WHERE used_at IS NULL
	`)
	if err != nil {
		return uuid.Nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		var storedHash string
		if err := rows.Scan(&id, &storedHash); err != nil {
			return uuid.Nil, err
		}
		if storedHash == target {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	return uuid.Nil, sql.ErrNoRows
}

// Answers sql.ErrNoRows for a secret that is already spent
func consumeRegistrationSecret(ctx context.Context, tx execer, id uuid.UUID) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE registration_secrets SET used_at = NOW() WHERE id = $1 AND used_at IS NULL
	`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Server) getRegistrationSecretsHandler(c *gin.Context) {
	settings := s.currentServerSettings()
	if settings.AllowSelfRegistration && settings.RequireRegistrationSecret {
		if err := s.ensureUnusedRegistrationSecret(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not ensure registration secret"})
			return
		}
	}
	secrets, err := s.listUnusedRegistrationSecrets()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list registration secrets"})
		return
	}
	if secrets == nil {
		secrets = []registrationSecretRow{}
	}
	c.JSON(http.StatusOK, gin.H{"secrets": secrets})
}

type generateSecretsRequest struct {
	Count int `json:"count"`
}

func (s *Server) postRegistrationSecretsHandler(c *gin.Context) {
	var req generateSecretsRequest
	_ = c.ShouldBindJSON(&req)
	count := req.Count
	if count <= 0 {
		count = 1
	}
	if count > 20 {
		count = 20
	}

	created := make([]registrationSecretRow, 0, count)
	for i := 0; i < count; i++ {
		row, err := s.generateRegistrationSecret()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate registration secret"})
			return
		}
		created = append(created, row)
	}
	c.JSON(http.StatusCreated, gin.H{"secrets": created})
}
