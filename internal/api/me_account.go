// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Self-service account endpoints for signed-in users

package api

import (
	"database/sql"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// The auth_provider field holds the sign-in plugin id, empty for a local password
type accountResponse struct {
	ID                        uuid.UUID `json:"id"`
	Username                  string    `json:"username"`
	Email                     string    `json:"email"`
	IsAdmin                   bool      `json:"is_admin"`
	FirstName                 *string   `json:"first_name"`
	LastName                  *string   `json:"last_name"`
	UILanguage                string    `json:"ui_language"`
	UITheme                   string    `json:"ui_theme"`
	PreferredAudioLanguage    *string   `json:"preferred_audio_language"`
	PreferredSubtitleLanguage *string   `json:"preferred_subtitle_language"`
	SubtitlesWhenForeignAudio bool      `json:"subtitles_when_foreign_audio"`
	TwoFactorEnabled          bool      `json:"two_factor_enabled"`
	KidsProfileEnabled        bool      `json:"kids_profile_enabled"`
	KidsModeActive            bool      `json:"kids_mode_active"`
	KidsMaxAge                *int      `json:"kids_max_age,omitempty"`
	KidsLibraryIDs            *[]string `json:"kids_library_ids,omitempty"`
	AuthProvider              string    `json:"auth_provider"`
	DisplayName               string    `json:"display_name"`
	ProfilePINSet             bool      `json:"profile_pin_set"`
	AvatarURL                 *string   `json:"avatar_url"`
}

func (s *Server) getMeAccount(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	account, err := s.loadUserAccount(userID)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load account"})
		return
	}
	account.KidsModeActive = requestKidsModeActive(c)
	// The limits ride along even in kids mode, where /me/kids refuses, so the device can filter its downloads offline
	if account.KidsProfileEnabled {
		kids, err := s.loadKidsSettings(userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load account"})
			return
		}
		account.KidsMaxAge = &kids.MaxAge
		account.KidsLibraryIDs = &kids.LibraryIDs
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, account)
}

func (s *Server) updateMeAccount(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Email                     string  `json:"email"`
		FirstName                 *string `json:"first_name"`
		LastName                  *string `json:"last_name"`
		UILanguage                string  `json:"ui_language"`
		UITheme                   string  `json:"ui_theme"`
		PreferredAudioLanguage    *string `json:"preferred_audio_language"`
		PreferredSubtitleLanguage *string `json:"preferred_subtitle_language"`
		SubtitlesWhenForeignAudio *bool   `json:"subtitles_when_foreign_audio"`
	}
	if !bindJSON(c, &req) {
		return
	}
	email, ok := normalizeEmail(req.Email)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter a valid email address"})
		return
	}
	req.Email = email
	uiLang := normalizeUILanguage(req.UILanguage)
	uiTheme := normalizeUITheme(req.UITheme)

	var dup uuid.UUID
	err := s.db.QueryRow(`SELECT id FROM users WHERE LOWER(email) = LOWER($1) AND id != $2`, req.Email, userID).Scan(&dup)
	if err == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "Email already in use"})
		return
	} else if err != sql.ErrNoRows {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not validate email"})
		return
	}

	foreignAudioSubtitles := false
	if req.SubtitlesWhenForeignAudio != nil {
		foreignAudioSubtitles = *req.SubtitlesWhenForeignAudio
	}

	_, err = s.db.Exec(`
		UPDATE users SET
			email = $2,
			first_name = $3,
			last_name = $4,
			ui_language = $5,
			ui_theme = $6,
			preferred_audio_language = $7,
			preferred_subtitle_language = $8,
			subtitles_when_foreign_audio = $9,
			updated_at = NOW()
		WHERE id = $1
	`, userID, req.Email, req.FirstName, req.LastName, uiLang, uiTheme,
		canonicalPreferencePtr(req.PreferredAudioLanguage), canonicalPreferencePtr(req.PreferredSubtitleLanguage), foreignAudioSubtitles)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update account"})
		return
	}

	account, err := s.loadUserAccount(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load account"})
		return
	}
	c.JSON(http.StatusOK, account)
}

func (s *Server) updateMePassword(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if !passwordAcceptable(c, req.NewPassword) {
		return
	}

	account, err := s.loginAccountByID(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load user"})
		return
	}
	if account.authProvider != "" {
		jsonError(c, http.StatusForbidden, ErrDirectoryAccount, "This account signs in through the directory")
		return
	}
	attemptKey := passwordAttemptKey(userID)
	if passwordFailures.exhausted(attemptKey) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(account.passwordHash), []byte(req.CurrentPassword)); err != nil {
		passwordFailures.allow(attemptKey)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Current password is incorrect"})
		return
	}
	passwordFailures.forget(attemptKey)
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}
	if _, err := s.updatePassword(c, userID, string(newHash), account.passwordHash); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update password"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Password updated"})
}

func (s *Server) deleteMeAccount(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !bindJSON(c, &req) {
		return
	}

	if !s.answerPasswordCheck(c, s.verifyAccountPassword(userID, req.Password)) {
		return
	}
	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not delete account"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := currentPrincipal(c, tx); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session expired, sign in again"})
		return
	}
	sole, err := soleUnlockedAdmin(c.Request.Context(), tx, userID)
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
	if err := tx.QueryRow(`DELETE FROM users WHERE id = $1 RETURNING avatar_file`, userID).Scan(&avatarFile); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete account"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not delete account"})
		return
	}
	s.removeAvatarFile(avatarFile.String)
	c.JSON(http.StatusOK, gin.H{"message": "Account deleted"})
}

func (s *Server) loadUserAccount(userID uuid.UUID) (accountResponse, error) {
	var acct accountResponse
	var firstName, lastName, audioLang, subLang sql.NullString
	var uiLang, uiTheme sql.NullString
	var foreignAudioSubtitles sql.NullBool
	var authProvider, avatarFile sql.NullString
	err := s.db.QueryRow(`
		SELECT id, username, email, is_admin,
		       first_name, last_name, ui_language, ui_theme,
		       preferred_audio_language, preferred_subtitle_language, subtitles_when_foreign_audio,
		       totp_enabled, kids_profile_enabled, auth_provider, profile_pin_hash IS NOT NULL AND profile_pin_hash <> '', avatar_file
		FROM users WHERE id = $1
	`, userID).Scan(
		&acct.ID, &acct.Username, &acct.Email, &acct.IsAdmin,
		&firstName, &lastName, &uiLang, &uiTheme,
		&audioLang, &subLang, &foreignAudioSubtitles, &acct.TwoFactorEnabled,
		&acct.KidsProfileEnabled, &authProvider, &acct.ProfilePINSet, &avatarFile,
	)
	if err != nil {
		return acct, err
	}
	acct.AvatarURL = avatarURL(avatarFile)
	acct.DisplayName = displayName(firstName.String, lastName.String, acct.Username)
	if firstName.Valid {
		acct.FirstName = &firstName.String
	}
	if lastName.Valid {
		acct.LastName = &lastName.String
	}
	acct.UILanguage = defaultUILanguage
	if uiLang.Valid && uiLang.String != "" {
		acct.UILanguage = uiLang.String
	}
	acct.UITheme = normalizeUITheme(uiTheme.String)
	if audioLang.Valid {
		acct.PreferredAudioLanguage = &audioLang.String
	}
	if subLang.Valid {
		acct.PreferredSubtitleLanguage = &subLang.String
	}
	acct.SubtitlesWhenForeignAudio = foreignAudioSubtitles.Valid && foreignAudioSubtitles.Bool
	acct.AuthProvider = authProvider.String
	return acct, nil
}

const defaultUILanguage = "en_US"

var uiLanguageShape = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)

// Accepts de_DE or a bare language. The server does not know the catalogs, so it only checks the shape
func normalizeUILanguage(lang string) string {
	if uiLanguageShape.MatchString(lang) {
		return lang
	}
	return defaultUILanguage
}

func normalizeUITheme(theme string) string {
	switch theme {
	case "dark", "light", "classic":
		return theme
	default:
		return ""
	}
}

// The name a profile picker shows, the full name when the account has one and the username otherwise
func displayName(first, last, username string) string {
	if name := strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last)); name != "" {
		return name
	}
	return username
}
