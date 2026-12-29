// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Revocable access sessions bind credentials to the device whose kids policy applies

package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var errSessionChanged = errors.New("the authenticated session has changed")

func loginDeviceID(c *gin.Context) string {
	if id, ok := webDeviceID(c); ok {
		return id
	}
	return webDevicePrefix + uuid.NewString()
}

func sessionIDFromClaims(claims jwt.MapClaims) uuid.UUID {
	raw, _ := claims["sid"].(string)
	id, _ := uuid.Parse(raw)
	return id
}

// Writes the session and the first refresh token of its chain through db, so a caller's transaction takes both or neither
func (s *Server) issueSession(ctx context.Context, db execer, user models.User, deviceID string) (AuthResponse, error) {
	sessionID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_sessions (id, user_id, device_id, expires_at) VALUES ($1, $2, $3, $4)`, sessionID, user.ID, deviceID, time.Now().Add(refreshTokenLifetime)); err != nil {
		return AuthResponse{}, err
	}
	token, expiresAt, err := s.signSessionToken(user.ID, user.Username, user.IsAdmin, sessionID)
	if err != nil {
		return AuthResponse{}, err
	}
	refresh, refreshExpiresAt, err := s.mintRefreshToken(ctx, db, user.ID, sessionID, "")
	if err != nil {
		return AuthResponse{}, err
	}
	return AuthResponse{Token: token, User: user, ExpiresAt: expiresAt, RefreshToken: refresh, RefreshExpiresAt: &refreshExpiresAt}, nil
}

func (s *Server) signSessionToken(userID uuid.UUID, username string, isAdmin bool, sessionID uuid.UUID) (string, time.Time, error) {
	expiresAt := time.Now().Add(24 * time.Hour)
	claims := jwt.MapClaims{
		"user_id":  userID.String(),
		"username": username,
		"is_admin": isAdmin,
		"sid":      sessionID.String(),
		"exp":      expiresAt.Unix(),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.config.JWTSecret))
	return token, expiresAt, err
}

func revokeUserSessions(ctx context.Context, db execer, userID uuid.UUID) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE user_id = $1`, userID); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM device_tokens WHERE user_id = $1`, userID)
	return err
}

// False when no account has that id
func (s *Server) updatePassword(c *gin.Context, userID uuid.UUID, hash, expectedHash string) (bool, error) {
	ctx := c.Request.Context()
	tx, err := accountTransaction(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		return false, err
	}
	if expectedHash != "" {
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = $1`, userID).Scan(&current); err != nil {
			return false, err
		}
		if current != expectedHash {
			return false, errSessionChanged
		}
	}
	found, err := replaceSignIn(ctx, tx, userID, `UPDATE users SET password_hash = $2, updated_at = NOW() WHERE id = $1`, hash)
	if err != nil || !found {
		return false, err
	}
	return true, tx.Commit()
}

// Mutations recheck the authorizing credential after acquiring the account transaction
func currentPrincipal(c *gin.Context, db rowQueryer) error {
	userID, err := uuid.Parse(c.GetString("user_id"))
	if err != nil {
		return errSessionChanged
	}
	var live bool
	if id := c.GetString("session_id"); id != "" {
		err = db.QueryRowContext(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM auth_sessions WHERE id = $1 AND user_id = $2 AND expires_at > $3)`, id, userID, time.Now()).Scan(&live)
	} else if id := c.GetString("device_token_id"); id != "" {
		err = db.QueryRowContext(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM device_tokens WHERE id = $1 AND user_id = $2)`, id, userID).Scan(&live)
	} else {
		return errSessionChanged
	}
	if err != nil {
		return err
	}
	if !live {
		return errSessionChanged
	}
	var admin, locked, kids bool
	err = db.QueryRowContext(c.Request.Context(), `SELECT is_admin, locked,
		COALESCE((SELECT active FROM device_kids_mode WHERE device_id = $2 AND user_id = $1), FALSE) FROM users WHERE id = $1`, userID, c.GetString("device_id")).Scan(&admin, &locked, &kids)
	if err != nil {
		return err
	}
	if locked || kids || isAdminContext(c) && !admin {
		return errSessionChanged
	}
	return nil
}

func accountTransaction(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := database.SQLDialect().LockAccounts(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// True when the account is an unlocked administrator and no other one exists, and sql.ErrNoRows when the account is gone
func soleUnlockedAdmin(ctx context.Context, db rowQueryer, id uuid.UUID) (bool, error) {
	var sole bool
	err := db.QueryRowContext(ctx, `SELECT u.is_admin AND NOT u.locked AND NOT EXISTS(
		SELECT 1 FROM users o WHERE o.is_admin = TRUE AND NOT o.locked AND o.id <> u.id) FROM users u WHERE u.id = $1`, id).Scan(&sole)
	return sole, err
}

// Runs a sign-in change whose $1 is the account id and ends every session and device token the old credentials opened, false when no account matched
func replaceSignIn(ctx context.Context, tx execer, userID uuid.UUID, update string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, update, append([]any{userID}, args...)...)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	return true, revokeUserSessions(ctx, tx, userID)
}
