// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Self-registration flow with secret validation, email PIN verification and account creation

package api

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/randtoken"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

type validateSecretRequest struct {
	Secret string `json:"secret"`
}

type registrationStartRequest struct {
	SessionID string `json:"session_id"`
	Email     string `json:"email"`
	Language  string `json:"language"`
}

type verifyPinRequest struct {
	SessionID string `json:"session_id"`
	PIN       string `json:"pin"`
}

type registrationCompleteRequest struct {
	SessionID string `json:"session_id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Password  string `json:"password"`
}

// Keyed per route, so one step does not spend the guessing budget of the next
func allowRegistrationAttempt(c *gin.Context, route string) bool {
	if loginLimiter.allow(route + ":" + clientKey(c)) {
		return true
	}
	jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
	return false
}

func (s *Server) registrationValidateSecret(c *gin.Context) {
	if !allowRegistrationAttempt(c, "registration-secret") {
		return
	}
	settings := s.currentServerSettings()
	if !s.selfRegistrationOpen() {
		jsonError(c, http.StatusForbidden, ErrSelfRegisterOff, "Self-registration is disabled")
		return
	}
	if !settings.RequireRegistrationSecret {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Registration secret is not required"})
		return
	}
	var req validateSecretRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Secret == "" {
		jsonError(c, http.StatusBadRequest, ErrSecretRequired, "Enter the registration secret")
		return
	}
	secretID, err := s.findUnusedRegistrationSecretID(req.Secret)
	if err == sql.ErrNoRows {
		jsonError(c, http.StatusUnauthorized, ErrInvalidSecret, "Invalid registration secret")
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	sessionID := uuid.New()
	expires := time.Now().Add(time.Hour)
	_, err = s.db.Exec(`
		INSERT INTO registration_sessions (id, secret_validated, expires_at, registration_secret_id)
		VALUES ($1, TRUE, $2, $3)
	`, sessionID, expires, secretID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create registration session"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"session_id": sessionID.String()})
}

func (s *Server) registrationStart(c *gin.Context) {
	if !allowRegistrationAttempt(c, "registration-start") {
		return
	}
	settings := s.currentServerSettings()
	if !s.selfRegistrationOpen() {
		jsonError(c, http.StatusForbidden, ErrSelfRegisterOff, "Self-registration is disabled")
		return
	}
	var req registrationStartRequest
	if !bindJSON(c, &req) {
		return
	}
	normalized, ok := normalizeEmail(req.Email)
	if !ok {
		jsonError(c, http.StatusBadRequest, ErrEmailInvalid, "Enter a valid email address")
		return
	}
	// Registration sessions key on the address, so it is stored folded
	emailAddr := strings.ToLower(normalized)

	// Only a holder of the secret may learn which addresses have an account
	sessionID := uuid.New()
	if settings.RequireRegistrationSecret {
		if req.SessionID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "session_id required"})
			return
		}
		var err error
		if sessionID, err = uuid.Parse(req.SessionID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid session_id"})
			return
		}
		var secretOK bool
		var expired time.Time
		err = s.db.QueryRow(`
			SELECT secret_validated, expires_at FROM registration_sessions WHERE id = $1
		`, sessionID).Scan(&secretOK, &expired)
		if err == sql.ErrNoRows || !secretOK || time.Now().After(expired) {
			jsonError(c, http.StatusUnauthorized, ErrSessionExpired, "Invalid or expired registration session")
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
			return
		}
	}

	var existing uuid.UUID
	if err := s.db.QueryRow(`SELECT id FROM users WHERE `+database.SQLDialect().Fold("email")+` = $1`, emailAddr).Scan(&existing); err == nil {
		jsonError(c, http.StatusConflict, ErrEmailRegistered, "Email already registered")
		return
	} else if err != sql.ErrNoRows {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	var active int
	_ = s.db.QueryRow(`
		SELECT COUNT(*) FROM registration_sessions
		WHERE email = $1 AND email_verified_at IS NULL AND expires_at > NOW()
	`, emailAddr).Scan(&active)
	if active >= 3 {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many pending registrations for this email"})
		return
	}

	pin, err := randomPIN()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate PIN"})
		return
	}
	pinHash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash PIN"})
		return
	}
	verifyToken := randtoken.New("")
	verifyHash := sha256Hex(verifyToken)
	expires := time.Now().Add(15 * time.Minute)

	if settings.RequireRegistrationSecret {
		_, err = s.db.Exec(`
			UPDATE registration_sessions
			SET email = $2, pin_hash = $3, verify_token_hash = $4, expires_at = $5, email_verified_at = NULL
			WHERE id = $1
		`, sessionID, emailAddr, string(pinHash), verifyHash, expires)
	} else {
		_, err = s.db.Exec(`
			INSERT INTO registration_sessions (id, email, pin_hash, verify_token_hash, secret_validated, expires_at)
			VALUES ($1, $2, $3, $4, TRUE, $5)
		`, sessionID, emailAddr, string(pinHash), verifyHash, expires)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save registration session"})
		return
	}

	verifyURL := s.configuredPublicAPIURL(c) + "/auth/registration/verify?token=" + verifyToken
	if err := s.sendRegistrationEmail(emailAddr, s.mailLanguage(req.Language), pin, verifyURL); err != nil {
		// Failed sends must not leave a pending row that counts toward the rate limit and blocks a retry
		if settings.RequireRegistrationSecret {
			_, _ = s.db.Exec(`UPDATE registration_sessions SET email = NULL, pin_hash = NULL, verify_token_hash = NULL WHERE id = $1`, sessionID)
		} else {
			_, _ = s.db.Exec(`DELETE FROM registration_sessions WHERE id = $1`, sessionID)
		}
		s.logDebug("registration email send failed for %s: %v", emailAddr, err)
		jsonError(c, http.StatusBadGateway, ErrVerificationMailFail, "Could not send the verification email. Check the email settings")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"session_id": sessionID.String(),
		"message":    "Verification email sent",
	})
}

func (s *Server) registrationVerifyPin(c *gin.Context) {
	if !allowRegistrationAttempt(c, "registration-pin") {
		return
	}
	var req verifyPinRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.SessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if req.PIN == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter the verification PIN"})
		return
	}
	sessionID, err := uuid.Parse(req.SessionID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid session_id"})
		return
	}
	switch err := s.verifyRegistrationSessionPIN(sessionID, req.PIN); {
	case errors.Is(err, errRegistrationSessionInvalid):
		jsonError(c, http.StatusUnauthorized, ErrSessionExpired, "Invalid or expired registration session")
		return
	case errors.Is(err, errRegistrationPINWrong):
		jsonError(c, http.StatusUnauthorized, ErrInvalidPIN, "Wrong verification code")
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"verified": true})
}

// Falls back to the first concrete CORS origin, never "*" or a wildcard list
func (s *Server) publicWebBase() string {
	if web := strings.TrimRight(s.configuredPublicWebURL(), "/"); web != "" {
		return web
	}
	if len(s.config.CORSOrigins) > 0 {
		return s.config.CORSOrigins[0]
	}
	return ""
}

func (s *Server) registrationVerifyLink(c *gin.Context) {
	base := s.publicWebBase()
	// Opened from a mail in a browser, so a refusal is a redirect the page can read and not a JSON answer
	if !loginLimiter.allow("registration-link:" + clientKey(c)) {
		c.Redirect(http.StatusFound, base+"/register?error=too_many_attempts")
		return
	}
	token := c.Query("token")
	if token == "" {
		c.Redirect(http.StatusFound, base+"/register?error=invalid_token")
		return
	}
	var sessionID uuid.UUID
	if err := s.db.QueryRow(`
		UPDATE registration_sessions SET email_verified_at = $2
		WHERE verify_token_hash = $1 AND email_verified_at IS NULL AND expires_at > $2 RETURNING id
	`, sha256Hex(token), time.Now()).Scan(&sessionID); err != nil {
		c.Redirect(http.StatusFound, base+"/register?error=invalid_token")
		return
	}
	redirect := fmt.Sprintf("%s/register?session=%s&verified=1", base, sessionID.String())
	c.Redirect(http.StatusFound, redirect)
}

func (s *Server) registrationComplete(c *gin.Context) {
	if !allowRegistrationAttempt(c, "registration-complete") {
		return
	}
	if !s.selfRegistrationOpen() {
		jsonError(c, http.StatusForbidden, ErrSelfRegisterOff, "Self-registration is disabled")
		return
	}
	var req registrationCompleteRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.SessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if strings.TrimSpace(req.FirstName) == "" || strings.TrimSpace(req.LastName) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter your first and last name"})
		return
	}
	if !passwordAcceptable(c, req.Password) {
		return
	}
	sessionID, err := uuid.Parse(req.SessionID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid session_id"})
		return
	}
	var emailAddr string
	var verifiedAt sql.NullTime
	var expires time.Time
	var secretID uuid.NullUUID
	err = s.db.QueryRow(`
		SELECT email, email_verified_at, expires_at, registration_secret_id FROM registration_sessions WHERE id = $1
	`, sessionID).Scan(&emailAddr, &verifiedAt, &expires, &secretID)
	if err == sql.ErrNoRows || !verifiedAt.Valid || time.Now().After(expires) {
		jsonError(c, http.StatusUnauthorized, ErrSessionExpired, "Email not verified or session expired")
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	username, err := s.generateUsername(req.FirstName, req.LastName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate username"})
		return
	}
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}

	user := models.User{
		ID:        uuid.New(),
		Username:  username,
		Email:     emailAddr,
		FirstName: &req.FirstName,
		LastName:  &req.LastName,
	}
	tx, err := s.db.BeginTx(c.Request.Context(), nil)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	// Session and secret are spent with the account they open, so neither opens a second one
	spent, err := tx.Exec(`DELETE FROM registration_sessions WHERE id = $1 AND email = $2 AND email_verified_at IS NOT NULL`, sessionID, emailAddr)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
		return
	}
	if n, err := spent.RowsAffected(); err != nil || n == 0 {
		jsonError(c, http.StatusUnauthorized, ErrSessionExpired, "Email not verified or session expired")
		return
	}
	if secretID.Valid {
		err := consumeRegistrationSecret(c.Request.Context(), tx, secretID.UUID)
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(c, http.StatusUnauthorized, ErrInvalidSecret, "Invalid registration secret")
			return
		}
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
			return
		}
	}
	_, err = tx.Exec(`
		INSERT INTO users (id, username, email, password_hash, is_admin, first_name, last_name)
		VALUES ($1, $2, $3, $4, FALSE, $5, $6)
	`, user.ID, username, emailAddr, string(hashedPassword), req.FirstName, req.LastName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create user"})
		return
	}
	session, err := s.issueSession(c.Request.Context(), tx, user, loginDeviceID(c))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
		return
	}
	s.grantDefaultLibraries(user.ID)
	if secretID.Valid {
		_ = s.ensureUnusedRegistrationSecret()
	}

	c.JSON(http.StatusCreated, session)
}

var (
	errRegistrationSessionInvalid = errors.New("invalid or expired registration session")
	errRegistrationPINWrong       = errors.New("wrong PIN")
)

// Counts wrong codes per session for the day a session lasts at most, since a guesser can spread its attempts over many addresses
var registrationPINFailures = newRateLimiter(5, 24*time.Hour)

// Sessions that only validated the secret have no PIN yet, so they count as invalid rather than a wrong guess
func (s *Server) verifyRegistrationSessionPIN(sessionID uuid.UUID, pin string) error {
	var pinHash sql.NullString
	var expires time.Time
	err := s.db.QueryRow(`
		SELECT pin_hash, expires_at FROM registration_sessions WHERE id = $1
	`, sessionID).Scan(&pinHash, &expires)
	if err == sql.ErrNoRows {
		return errRegistrationSessionInvalid
	}
	if err != nil {
		return err
	}
	// Another mail brings another code, so the count belongs to the code and not to the session
	if !pinHash.Valid || time.Now().After(expires) || registrationPINFailures.exhausted(pinHash.String) {
		return errRegistrationSessionInvalid
	}
	if err := bcrypt.CompareHashAndPassword([]byte(pinHash.String), []byte(pin)); err != nil {
		registrationPINFailures.allow(pinHash.String)
		return errRegistrationPINWrong
	}
	// Another start may have swapped the address while the comparison ran
	result, err := s.db.Exec(`UPDATE registration_sessions SET email_verified_at = NOW() WHERE id = $1 AND pin_hash = $2`, sessionID, pinHash.String)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errRegistrationSessionInvalid
	}
	return nil
}

func randomPIN() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func (s *Server) generateUsername(firstName, lastName string) (string, error) {
	base := sanitizeUsernamePart(firstName) + "." + sanitizeUsernamePart(lastName)
	if base == "." {
		return "", errors.New("invalid name")
	}
	candidate := base
	for i := range 100 {
		var existing uuid.UUID
		err := s.db.QueryRow(`SELECT id FROM users WHERE username = $1`, candidate).Scan(&existing)
		if err == sql.ErrNoRows {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
		candidate = fmt.Sprintf("%s%d", base, i+1)
	}
	return "", errors.New("could not allocate username")
}

var underscoreRunPattern = regexp.MustCompile(`_+`)

func sanitizeUsernamePart(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else if r == ' ' || r == '-' || r == '_' {
			b.WriteRune('_')
		}
	}
	out := underscoreRunPattern.ReplaceAllString(b.String(), "_")
	return strings.Trim(out, "_")
}
