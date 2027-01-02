// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Sign-in through a plugin directory, with the shared account linking rules, the ticket exchange, login status and admin detach

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// Bcrypt never verifies against it, so a directory-linked row cannot sign in locally by accident
const directoryPasswordHash = "!directory"

var (
	errDirectoryConflict = errors.New("a different directory account is already linked to this username")
	errDirectoryLocal    = errors.New("a local account already uses this username")
	errDirectoryUsername = errors.New("the directory returned an unusable username")
	errDirectoryAccount  = errors.New("this account signs in through the directory")
	errWrongPassword     = errors.New("wrong password")
	errPasswordAttempts  = errors.New("too many wrong passwords for this account")
)

var usernameSpaceRe = regexp.MustCompile(`\s+`)

type loginAccount struct {
	user         models.User
	passwordHash string
	authProvider string
	locked       bool
	totpEnabled  bool
	awaitsLink   bool
}

const loginAccountColumns = `id, username, email, password_hash, COALESCE(auth_provider, ''), is_admin,
	locked, totp_enabled`

func scanLoginAccount(row *sql.Row) (loginAccount, error) {
	var a loginAccount
	err := row.Scan(&a.user.ID, &a.user.Username, &a.user.Email, &a.passwordHash, &a.authProvider,
		&a.user.IsAdmin, &a.locked, &a.totpEnabled)
	return a, err
}

func (s *Server) loginAccountByIdentifier(identifier string) (loginAccount, error) {
	return scanLoginAccount(s.db.QueryRow(`SELECT `+loginAccountColumns+` FROM users
		WHERE LOWER(username) = LOWER($1) OR LOWER(email) = LOWER($1) LIMIT 1`, identifier))
}

func (s *Server) loginAccountByID(id uuid.UUID) (loginAccount, error) {
	return scanLoginAccount(s.db.QueryRow(`SELECT `+loginAccountColumns+` FROM users WHERE id = $1`, id))
}

// Refuses a local account of the same name unless an admin linked it, since some directories let users pick their name
func (s *Server) resolveDirectoryUser(ctx context.Context, providerID string, identity plugins.Identity) (loginAccount, error) {
	username := usernameSpaceRe.ReplaceAllString(strings.TrimSpace(identity.Username), ".")
	if username == "" || len(username) > 255 {
		return loginAccount{}, errDirectoryUsername
	}

	account, err := scanLoginAccount(s.db.QueryRow(`SELECT `+loginAccountColumns+` FROM users
		WHERE auth_provider = $1 AND auth_external_id = $2`, providerID, identity.ID))
	if err == nil {
		return account, nil
	}
	if err != sql.ErrNoRows {
		return loginAccount{}, err
	}

	account, err = scanLoginAccount(s.db.QueryRow(`SELECT `+loginAccountColumns+` FROM users
		WHERE LOWER(username) = LOWER($1)`, username))
	if err == nil {
		if account.authProvider == "" {
			return loginAccount{}, errDirectoryLocal
		}
		if account.authProvider == providerID {
			var awaits bool
			if err := s.db.QueryRowContext(ctx, `SELECT auth_external_id IS NULL FROM users WHERE id = $1`, account.user.ID).Scan(&awaits); err != nil {
				return loginAccount{}, err
			}
			if awaits {
				account.awaitsLink = true
				return account, nil
			}
		}
		return loginAccount{}, errDirectoryConflict
	}
	if err != sql.ErrNoRows {
		return loginAccount{}, err
	}

	emailAddr := s.directoryEmail(identity.Email, username, providerID, uuid.Nil)
	isAdmin := identity.Admin != nil && *identity.Admin
	userID := uuid.New()
	if _, err := s.db.Exec(`
		INSERT INTO users (id, username, email, password_hash, is_admin, first_name, last_name, ui_language, auth_provider, auth_external_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, userID, username, emailAddr, directoryPasswordHash, isAdmin, database.NullIfBlank(identity.FirstName), database.NullIfBlank(identity.LastName),
		s.currentServerSettings().DefaultLanguage, providerID, identity.ID); err != nil {
		return loginAccount{}, err
	}
	s.grantDefaultLibraries(userID)
	return loginAccount{
		user:         models.User{ID: userID, Username: username, Email: emailAddr, IsAdmin: isAdmin},
		passwordHash: directoryPasswordHash,
		authProvider: providerID,
	}, nil
}

// The directory's address when no other account uses it, else a placeholder under the reserved .invalid domain
func (s *Server) directoryEmail(candidate, username, providerID string, ownerID uuid.UUID) string {
	if addr, ok := normalizeEmail(candidate); ok {
		var other uuid.UUID
		if s.db.QueryRow(`SELECT id FROM users WHERE LOWER(email) = LOWER($1) AND id <> $2`, addr, ownerID).Scan(&other) == sql.ErrNoRows {
			return addr
		}
	}
	return strings.ToLower(username) + "@" + providerID + ".invalid"
}

// Carries the directory's name, address and admin verdict onto the account on every sign-in, never demoting the last admin
func (s *Server) syncDirectoryProfile(ctx context.Context, account loginAccount, identity plugins.Identity) (loginAccount, error) {
	tx, err := accountTransaction(ctx, s.db)
	if err != nil {
		return loginAccount{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRow(`SELECT is_admin, locked FROM users WHERE id = $1`, account.user.ID).Scan(&account.user.IsAdmin, &account.locked); err != nil {
		return loginAccount{}, err
	}
	sets := []string{"updated_at = NOW()"}
	args := []any{account.user.ID}
	add := func(column string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if identity.Email != "" {
		if addr := s.directoryEmail(identity.Email, account.user.Username, account.authProvider, account.user.ID); addr != account.user.Email && !strings.HasSuffix(addr, ".invalid") {
			add("email", addr)
			account.user.Email = addr
		}
	}
	if identity.FirstName != "" {
		add("first_name", strings.TrimSpace(identity.FirstName))
	}
	if identity.LastName != "" {
		add("last_name", strings.TrimSpace(identity.LastName))
	}
	if identity.Admin != nil && *identity.Admin != account.user.IsAdmin {
		sole, err := soleUnlockedAdmin(ctx, tx, account.user.ID)
		if err != nil {
			return loginAccount{}, err
		}
		if !sole {
			add("is_admin", *identity.Admin)
			account.user.IsAdmin = *identity.Admin
		}
	}
	if len(sets) == 1 {
		return account, nil
	}
	if _, err := tx.Exec(`UPDATE users SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
		return loginAccount{}, err
	}
	return account, tx.Commit()
}

func (s *Server) answerDirectoryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errDirectoryConflict):
		jsonError(c, http.StatusConflict, ErrDirectoryConflict, "A different directory account is already linked to this username")
	case errors.Is(err, errDirectoryLocal):
		jsonError(c, http.StatusConflict, ErrDirectoryLocalAccount, "A local account already uses this username. An administrator can link it to the directory")
	case errors.Is(err, errDirectoryUsername):
		jsonError(c, http.StatusBadGateway, ErrDirectoryUnavailable, "The directory returned an unusable username")
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create the account"})
	}
}

// The ticket survives a pending second factor and is spent on success, and while one exchange runs no other can claim it
func (s *Server) exchangeSSOTicket(c *gin.Context) {
	if !loginLimiter.allow("sso:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var req struct {
		Ticket   string `json:"ticket"`
		Verifier string `json:"verifier"`
		TOTPCode string `json:"totp_code"`
	}
	if !bindJSON(c, &req) {
		return
	}
	ticket := strings.TrimSpace(req.Ticket)
	providerID, identity, ok := plugins.ClaimAuthTicket(ticket, req.Verifier)
	if !ok {
		jsonError(c, http.StatusUnauthorized, ErrSSOTicketInvalid, "This sign-in has expired. Start again")
		return
	}
	spent := false
	defer func() { plugins.ReleaseAuthTicket(ticket, spent) }()
	spent = s.finishDirectoryLogin(c, providerID, identity, req.TOTPCode)
}

// The profile follows the directory, and a marked account takes its directory id, only once the lock and second-factor checks passed
func (s *Server) finishDirectoryLogin(c *gin.Context, providerID string, identity plugins.Identity, totpCode string) bool {
	account, err := s.resolveDirectoryUser(c.Request.Context(), providerID, identity)
	if err != nil {
		s.answerDirectoryError(c, err)
		return false
	}
	return s.finishLogin(c, account, signInMethodDirectory, totpCode, func(account loginAccount) (loginAccount, error) {
		if account.awaitsLink {
			if err := s.claimDirectoryLink(c.Request.Context(), account.user.ID, providerID, identity.ID); err != nil {
				return loginAccount{}, err
			}
		}
		return s.syncDirectoryProfile(c.Request.Context(), account, identity)
	})
}

// Only the first identity to arrive takes the account, so a second one of the same name meets errDirectoryConflict
func (s *Server) claimDirectoryLink(ctx context.Context, userID uuid.UUID, providerID, externalID string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE users SET auth_external_id = $1, updated_at = NOW()
		WHERE id = $2 AND auth_provider = $3 AND auth_external_id IS NULL`, externalID, userID, providerID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errDirectoryConflict
	}
	return nil
}

func passwordAttemptKey(userID uuid.UUID) string {
	return "account:" + userID.String()
}

func (s *Server) verifyAccountPassword(userID uuid.UUID, password string) error {
	key := passwordAttemptKey(userID)
	if passwordFailures.exhausted(key) {
		return errPasswordAttempts
	}
	err := s.checkAccountPassword(userID, password)
	switch {
	case err == nil:
		passwordFailures.forget(key)
	case errors.Is(err, errWrongPassword):
		passwordFailures.allow(key)
	}
	return err
}

// Directory-linked accounts are checked against their directory, which needs a running password provider
func (s *Server) checkAccountPassword(userID uuid.UUID, password string) error {
	account, err := s.loginAccountByID(userID)
	if err != nil {
		return err
	}
	if account.authProvider == "" {
		if bcrypt.CompareHashAndPassword([]byte(account.passwordHash), []byte(password)) != nil {
			return errWrongPassword
		}
		return nil
	}
	provider, ok := plugins.PasswordAuthProvider()
	if !ok || provider.PluginID != account.authProvider || password == "" {
		return errDirectoryAccount
	}
	if _, err := provider.Authenticate(account.user.Username, password); err != nil {
		if errors.Is(err, plugins.ErrAuthRejected) || errors.Is(err, plugins.ErrAuthUnknownUser) {
			return errWrongPassword
		}
		return err
	}
	return nil
}

func (s *Server) accountUsesDirectory(userID uuid.UUID) bool {
	var provider sql.NullString
	if err := s.db.QueryRow(`SELECT auth_provider FROM users WHERE id = $1`, userID).Scan(&provider); err != nil {
		return false
	}
	return provider.Valid && provider.String != ""
}

func (s *Server) ssoStatus(c *gin.Context) gin.H {
	type providerInfo struct {
		PluginID string `json:"plugin_id"`
		Name     string `json:"name"`
		StartURL string `json:"start_url,omitempty"`
	}
	status := gin.H{"active": plugins.SSOActive()}
	if provider, ok := plugins.PasswordAuthProvider(); ok {
		status["password"] = providerInfo{PluginID: provider.PluginID, Name: provider.Name}
	}
	redirects := []providerInfo{}
	for _, provider := range plugins.RedirectAuthProviders() {
		redirects = append(redirects, providerInfo{
			PluginID: provider.PluginID,
			Name:     provider.Name,
			StartURL: s.configuredPublicAPIURL(c) + "/plugins/" + provider.PluginID + "/callback?start=1",
		})
	}
	status["redirect"] = redirects
	return status
}

// Stays closed while a directory signs users in, whatever the setting says, since accounts come from the directory then
func (s *Server) selfRegistrationOpen() bool {
	return s.currentServerSettings().AllowSelfRegistration && !plugins.SSOActive()
}

// Turns a directory-linked account back into a local one with the password the admin sets, for retiring the directory plugin
func (s *Server) detachAdminUserDirectory(c *gin.Context) {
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
	if !s.accountUsesDirectory(id) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This account is not linked to a directory"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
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
	found, err := replaceSignIn(c.Request.Context(), tx, id, `UPDATE users SET auth_provider = '', auth_external_id = NULL, password_hash = $2, updated_at = NOW()
		WHERE id = $1`, string(hash))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Account detached from the directory"})
}

// The password stops working at once. The next sign-in through the provider takes over the account
func (s *Server) linkAdminUserDirectory(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return
	}
	var body struct {
		Provider string `json:"provider"`
	}
	if !bindJSON(c, &body) {
		return
	}
	if !authProviderRunning(body.Provider) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No sign-in provider of that name is running"})
		return
	}
	if self, ok := s.currentUserID(c); ok && self == id {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Link your own account from another administrator account"})
		return
	}
	if s.accountUsesDirectory(id) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This account is already linked to a directory"})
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
	found, err := replaceSignIn(c.Request.Context(), tx, id, `UPDATE users SET auth_provider = $2, auth_external_id = NULL, password_hash = $3, updated_at = NOW()
		WHERE id = $1 AND COALESCE(auth_provider, '') = ''`, body.Provider, directoryPasswordHash)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not update user"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Account waits for its first directory sign-in"})
}

func authProviderRunning(pluginID string) bool {
	if provider, ok := plugins.PasswordAuthProvider(); ok && provider.PluginID == pluginID {
		return true
	}
	for _, provider := range plugins.RedirectAuthProviders() {
		if provider.PluginID == pluginID {
			return true
		}
	}
	return false
}

// Answers a failed check the way every self-service action does and reports whether the caller may go on
func (s *Server) answerPasswordCheck(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, errWrongPassword):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Incorrect password"})
	case errors.Is(err, errPasswordAttempts):
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
	case errors.Is(err, errDirectoryAccount):
		jsonError(c, http.StatusForbidden, ErrDirectoryAccount, "This account signs in through the directory")
	default:
		jsonError(c, http.StatusServiceUnavailable, ErrDirectoryUnavailable, "Could not reach the directory")
	}
	return false
}
