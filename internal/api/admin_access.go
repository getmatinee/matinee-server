// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin endpoints for user management and library access grants

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/email"
	"github.com/getmatinee/matinee-server/internal/randtoken"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// Answers every refusal itself with exactly one body. Kids mode refuses an admin too, since the device hides the admin surfaces
func (s *Server) authenticateAdminToken(c *gin.Context, token string) bool {
	if token == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Admin token required"})
		return false
	}
	c.Request.Header.Set("Authorization", "Bearer "+token)
	if !s.authenticateContext(c) {
		return false
	}
	if !isAdminContext(c) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Admin token required"})
		return false
	}
	if requestKidsModeActive(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "kids_mode_active"})
		return false
	}
	return true
}

func (s *Server) listAdminUsers(c *gin.Context) {
	rows, err := s.db.Query(`
		SELECT id, username, email, is_admin, locked, totp_enabled,
		       first_name, last_name, COALESCE(auth_provider, ''),
		       COALESCE(auth_provider, '') <> '' AND auth_external_id IS NULL, created_at, avatar_file
		FROM users ORDER BY created_at
	`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list users"})
		return
	}
	defer rows.Close()

	type userRow struct {
		ID               uuid.UUID `json:"id"`
		Username         string    `json:"username"`
		Email            string    `json:"email"`
		IsAdmin          bool      `json:"is_admin"`
		Locked           bool      `json:"locked"`
		TwoFactorEnabled bool      `json:"two_factor_enabled"`
		FirstName        *string   `json:"first_name"`
		LastName         *string   `json:"last_name"`
		AuthProvider     string    `json:"auth_provider"`
		LinkPending      bool      `json:"link_pending"`
		CreatedAt        time.Time `json:"created_at"`
		AvatarURL        *string   `json:"avatar_url"`
	}
	users := []userRow{}
	for rows.Next() {
		var u userRow
		var first, last, avatarFile sql.NullString
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.IsAdmin, &u.Locked, &u.TwoFactorEnabled, &first, &last, &u.AuthProvider, &u.LinkPending, &u.CreatedAt, &avatarFile); err != nil {
			s.logDebug("admin users: skipped a row that failed to scan: %v", err)
			continue
		}
		if first.Valid {
			u.FirstName = &first.String
		}
		if last.Valid {
			u.LastName = &last.String
		}
		u.AvatarURL = avatarURL(avatarFile)
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not list users"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"users": users, "password_links": s.passwordResetAvailable()})
}

func (s *Server) updateAdminUser(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	var body struct {
		Username *string `json:"username"`
		Email    *string `json:"email"`
		IsAdmin  *bool   `json:"is_admin"`
		Locked   *bool   `json:"locked"`
	}
	if !bindJSON(c, &body) {
		return
	}

	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session expired, sign in again"})
		return
	}
	sole, err := soleUnlockedAdmin(c.Request.Context(), tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check administrator access"})
		return
	}
	if sole && ((body.IsAdmin != nil && !*body.IsAdmin) || (body.Locked != nil && *body.Locked)) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Cannot demote or lock the last admin account"})
		return
	}

	sets := []string{"updated_at = NOW()"}
	args := []any{id}
	if body.Username != nil {
		uname := strings.TrimSpace(*body.Username)
		if uname == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Username cannot be empty"})
			return
		}
		var dup uuid.UUID
		if tx.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND id <> $2`, uname, id).Scan(&dup) == nil {
			c.JSON(http.StatusConflict, gin.H{"error": "Username already in use"})
			return
		}
		sets = append(sets, fmt.Sprintf("username = $%d", len(args)+1))
		args = append(args, uname)
	}
	if body.Email != nil {
		emailAddr, ok := normalizeEmail(*body.Email)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Enter a valid email address"})
			return
		}
		var dup uuid.UUID
		if tx.QueryRow(`SELECT id FROM users WHERE LOWER(email) = LOWER($1) AND id <> $2`, emailAddr, id).Scan(&dup) == nil {
			c.JSON(http.StatusConflict, gin.H{"error": "Email already in use"})
			return
		}
		sets = append(sets, fmt.Sprintf("email = $%d", len(args)+1))
		args = append(args, emailAddr)
	}
	if body.IsAdmin != nil {
		sets = append(sets, fmt.Sprintf("is_admin = $%d", len(args)+1))
		args = append(args, *body.IsAdmin)
	}
	if body.Locked != nil {
		sets = append(sets, fmt.Sprintf("locked = $%d", len(args)+1))
		args = append(args, *body.Locked)
	}
	if len(sets) == 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No changes provided"})
		return
	}

	if _, err := tx.Exec(`UPDATE users SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update user"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "User updated"})
}

type createUserRequest struct {
	Username  string `json:"username"`
	Email     string `json:"email"`
	Password  string `json:"password"`
	IsAdmin   bool   `json:"is_admin"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	SendEmail bool   `json:"send_email"`
}

// New accounts get the default library grants. With send_email and no password, the mailed link is the only way in
func (s *Server) createAdminUser(c *gin.Context) {
	var req createUserRequest
	if !bindJSON(c, &req) {
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" || strings.ContainsAny(username, " \t\r\n") || len(username) > 255 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter a username without spaces"})
		return
	}
	emailAddr, ok := normalizeEmail(req.Email)
	if !ok {
		jsonError(c, http.StatusBadRequest, ErrEmailInvalid, "Enter a valid email address")
		return
	}
	if req.SendEmail && !s.passwordResetAvailable() {
		jsonError(c, http.StatusBadRequest, ErrMailNotConfigured, "Email delivery or the public web URL is not configured")
		return
	}
	if req.SendEmail && req.Password == "" {
		req.Password = randtoken.New("")
	}
	if !passwordAcceptable(c, req.Password) {
		return
	}
	var taken int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE LOWER(username) = LOWER($1)`, username).Scan(&taken); err == nil && taken > 0 {
		jsonError(c, http.StatusConflict, ErrUserExists, "Username already taken")
		return
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE LOWER(email) = LOWER($1)`, emailAddr).Scan(&taken); err == nil && taken > 0 {
		jsonError(c, http.StatusConflict, ErrEmailRegistered, "Email already registered")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}
	userID := uuid.New()
	_, err = s.db.Exec(`
		INSERT INTO users (id, username, email, password_hash, is_admin, first_name, last_name, ui_language)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, userID, username, emailAddr, string(hash), req.IsAdmin,
		database.NullIfBlank(req.FirstName), database.NullIfBlank(req.LastName), s.currentServerSettings().DefaultLanguage)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create user"})
		return
	}
	s.grantDefaultLibraries(userID)

	if req.SendEmail {
		link, err := s.issuePasswordLink(userID, welcomeLinkLifetime)
		if err == nil {
			err = s.queueMail(emailAddr, email.Welcome(s.userMailLanguage(userID), s.instanceDisplayName(), username, link))
		}
		if err != nil {
			s.logDebug("welcome mail for %s not queued: %v", username, err)
			c.JSON(http.StatusCreated, gin.H{"id": userID, "email_sent": false})
			return
		}
	}
	c.JSON(http.StatusCreated, gin.H{"id": userID, "email_sent": req.SendEmail})
}

func (s *Server) clearAdminUserTOTP(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	res, err := s.db.Exec(`UPDATE users SET totp_secret = NULL, totp_enabled = FALSE, updated_at = NOW() WHERE id = $1`, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update user"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Second factor removed"})
}

func (s *Server) resetAdminUserPassword(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	var body struct {
		NewPassword string `json:"new_password"`
	}
	if !bindJSON(c, &body) {
		return
	}
	if !passwordAcceptable(c, body.NewPassword) {
		return
	}
	if s.accountUsesDirectory(id) {
		jsonError(c, http.StatusForbidden, ErrDirectoryAccount, "This account signs in through the directory. Detach it to set a password")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}
	found, err := s.updatePassword(c, id, string(hash), "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update password"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Password reset"})
}

func (s *Server) deleteAdminUser(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	if self, ok := s.currentUserID(c); ok && self == id {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Use account settings to delete your own account"})
		return
	}
	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not delete user"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session expired, sign in again"})
		return
	}
	sole, err := soleUnlockedAdmin(c.Request.Context(), tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check administrator access"})
		return
	}
	if sole {
		c.JSON(http.StatusForbidden, gin.H{"error": "Cannot delete the last admin account"})
		return
	}
	// The file name comes back from the delete itself, so a picture uploaded a moment earlier goes with the account
	var avatarFile sql.NullString
	if err := tx.QueryRow(`DELETE FROM users WHERE id = $1 RETURNING avatar_file`, id).Scan(&avatarFile); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete user"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not delete user"})
		return
	}
	s.removeAvatarFile(avatarFile.String)
	c.JSON(http.StatusOK, gin.H{"message": "User deleted"})
}

// Every library with whether the user holds an explicit grant. Admins implicitly see everything
func (s *Server) getAdminUserLibraries(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	rows, err := s.db.Query(`
		SELECT l.id, l.name, l.library_type,
		       EXISTS (SELECT 1 FROM library_permissions lp WHERE lp.library_id = l.id AND lp.user_id = $1) AS granted
		FROM libraries l ORDER BY l.name
	`, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load libraries"})
		return
	}
	defer rows.Close()
	type libRow struct {
		ID          uuid.UUID `json:"id"`
		Name        string    `json:"name"`
		LibraryType string    `json:"library_type"`
		Granted     bool      `json:"granted"`
	}
	libs := []libRow{}
	for rows.Next() {
		var l libRow
		if err := rows.Scan(&l.ID, &l.Name, &l.LibraryType, &l.Granted); err != nil {
			s.logDebug("library grants: skipped a row that failed to scan: %v", err)
			continue
		}
		libs = append(libs, l)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load libraries"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"user_id": id, "libraries": libs})
}

func (s *Server) updateAdminUserLibraries(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	var body struct {
		LibraryIDs []string `json:"library_ids"`
	}
	if !bindJSON(c, &body) {
		return
	}
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists); err != nil || !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}

	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update access"})
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := replaceJoinRows(tx, "library_permissions", "user_id", "library_id", id, parseUUIDs(body.LibraryIDs)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update access"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update access"})
		return
	}
	committed = true
	c.JSON(http.StatusOK, gin.H{"message": "Library access updated"})
}
