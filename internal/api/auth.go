// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Registration, login with an optional TOTP second factor, JWT issuance and the auth middleware

package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/randtoken"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"
)

type RegisterRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
	Local    bool   `json:"local"`
}

type AuthResponse struct {
	Token            string      `json:"token"`
	User             models.User `json:"user"`
	ExpiresAt        time.Time   `json:"expires_at"`
	RefreshToken     string      `json:"refresh_token,omitempty"`
	RefreshExpiresAt *time.Time  `json:"refresh_expires_at,omitempty"`
}

const (
	refreshTokenPrefix   = "mrt_"
	refreshTokenLifetime = 30 * 24 * time.Hour
	// Window in which a rotated token still returns its replacement after a lost response, later it is a replay
	refreshReuseGrace = 60 * time.Second
	// Receipts older than a token lifetime cannot name an ancestor that still exists
	refreshRotationRetention = "30 days"
)

// Stores only the hash, and chain is the auth session the token renews
func (s *Server) mintRefreshToken(ctx context.Context, db execer, userID, chain uuid.UUID, previous string) (string, time.Time, error) {
	var token string
	if previous == "" {
		token = randtoken.New(refreshTokenPrefix)
	} else {
		token = s.refreshReplacement(previous)
	}
	expiresAt := time.Now().Add(refreshTokenLifetime)
	_, err := db.ExecContext(ctx, `
		INSERT INTO refresh_tokens (user_id, token_hash, chain, expires_at)
		VALUES ($1, $2, $3, $4)
	`, userID, sha256Hex(token), chain, expiresAt)
	if err != nil {
		return "", time.Time{}, err
	}
	if previous != "" {
		_, err = db.ExecContext(ctx, `INSERT INTO refresh_rotations (previous_hash, replacement_hash, chain, valid_until) VALUES ($1, $2, $3, $4)`, sha256Hex(previous), sha256Hex(token), chain, time.Now().Add(refreshReuseGrace))
		if err != nil {
			return "", time.Time{}, err
		}
	}
	return token, expiresAt, nil
}

// Reconstructs the immediate successor without storing bearer credentials in the database
func (s *Server) refreshReplacement(previous string) string {
	mac := hmac.New(sha256.New, []byte(s.config.JWTSecret))
	_, _ = mac.Write([]byte("matinee-refresh-rotation\x00" + previous))
	return refreshTokenPrefix + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Storage failures roll back the consumption so the client can retry
func (s *Server) refreshSession(c *gin.Context) {
	// Every open app of a household renews its session from one address, so only refused tokens count
	refreshKey := "refresh:" + clientKey(c)
	if loginLimiter.exhausted(refreshKey) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var req struct {
		RefreshToken string `json:"refresh_token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !strings.HasPrefix(req.RefreshToken, refreshTokenPrefix) {
		loginLimiter.allow(refreshKey)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Refresh token required"})
		return
	}

	storageError := func(err error) {
		s.logDebug("refresh token rotation failed: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not refresh session"})
	}
	ctx := c.Request.Context()
	tx, err := accountTransaction(ctx, s.db)
	if err != nil {
		storageError(err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	var user models.User
	var locked bool
	var expiresAt time.Time
	var chain uuid.UUID
	// Taking the token with the first write serializes consumers on both SQLite and PostgreSQL
	err = tx.QueryRowContext(ctx, `
		DELETE FROM refresh_tokens WHERE token_hash = $1 RETURNING user_id, chain, expires_at
	`, sha256Hex(req.RefreshToken)).Scan(&user.ID, &chain, &expiresAt)
	reused := errors.Is(err, sql.ErrNoRows)
	if reused {
		err = tx.QueryRowContext(ctx, `
			SELECT r.user_id, r.chain, r.expires_at FROM refresh_rotations g
			JOIN refresh_tokens r ON r.token_hash = g.replacement_hash
			WHERE g.previous_hash = $1 AND g.replacement_hash = $2 AND g.valid_until > $3
		`, sha256Hex(req.RefreshToken), sha256Hex(s.refreshReplacement(req.RefreshToken)), time.Now()).Scan(&user.ID, &chain, &expiresAt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Tokens nobody can spend any more are replays when the chain remembers consuming them
		chain, err = s.refreshTokenChain(ctx, tx, req.RefreshToken)
		if err != nil {
			storageError(err)
			return
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE id = $1`, chain); err != nil {
			storageError(err)
			return
		}
		if err := tx.Commit(); err != nil {
			storageError(err)
			return
		}
		loginLimiter.allow(refreshKey)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid refresh token"})
		return
	}
	if err != nil {
		storageError(err)
		return
	}
	err = tx.QueryRowContext(ctx, `
		SELECT username, email, is_admin, locked FROM users WHERE id = $1
	`, user.ID).Scan(&user.Username, &user.Email, &user.IsAdmin, &locked)
	if err != nil {
		storageError(err)
		return
	}
	if locked || !time.Now().Before(expiresAt) {
		if err := tx.Commit(); err != nil {
			storageError(err)
			return
		}
		loginLimiter.allow(refreshKey)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid refresh token"})
		return
	}

	if _, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET expires_at = $2 WHERE id = $1`, chain, time.Now().Add(refreshTokenLifetime)); err != nil {
		storageError(err)
		return
	}
	token, tokenExpires, err := s.signSessionToken(user.ID, user.Username, user.IsAdmin, chain)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate token"})
		return
	}
	refresh, refreshExpires := s.refreshReplacement(req.RefreshToken), expiresAt
	if !reused {
		refresh, refreshExpires, err = s.mintRefreshToken(ctx, tx, user.ID, chain, req.RefreshToken)
		if err != nil {
			storageError(err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		storageError(err)
		return
	}
	c.JSON(http.StatusOK, AuthResponse{
		Token:            token,
		User:             user,
		ExpiresAt:        tokenExpires,
		RefreshToken:     refresh,
		RefreshExpiresAt: &refreshExpires,
	})
}

// Finds consumed tokens too, and uuid.Nil means no chain ever issued it
func (s *Server) refreshTokenChain(ctx context.Context, db rowQueryer, token string) (uuid.UUID, error) {
	var chain uuid.UUID
	hash := sha256Hex(token)
	err := db.QueryRowContext(ctx, `SELECT chain FROM refresh_tokens WHERE token_hash = $1`, hash).Scan(&chain)
	if err == nil {
		return chain, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, err
	}
	err = db.QueryRowContext(ctx, `SELECT chain FROM refresh_rotations WHERE previous_hash = $1`, hash).Scan(&chain)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	return chain, err
}

// Bcrypt refuses more than 72 bytes, so a longer password is answered as the user's mistake rather than a server error
func passwordAcceptable(c *gin.Context, password string) bool {
	if len(password) < 8 {
		jsonError(c, http.StatusBadRequest, ErrPasswordTooShort, "The password needs at least 8 characters")
		return false
	}
	if len(password) > 72 {
		jsonError(c, http.StatusBadRequest, ErrPasswordTooLong, "The password can have at most 72 bytes")
		return false
	}
	return true
}

func (s *Server) register(c *gin.Context) {
	if !loginLimiter.allow("register:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}

	// First screen of a new install, so every refusal says what to fix rather than echoing a validator
	var req RegisterRequest
	if !bindJSON(c, &req) {
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter a username"})
		return
	}
	email, ok := normalizeEmail(req.Email)
	if !ok {
		jsonError(c, http.StatusBadRequest, ErrEmailInvalid, "Enter a valid email address")
		return
	}
	req.Email = email
	if !passwordAcceptable(c, req.Password) {
		return
	}

	exists, err := s.adminExists()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check admin status"})
		return
	}
	if exists {
		c.JSON(http.StatusForbidden, gin.H{"error": "Registration disabled after initial setup"})
		return
	}

	var existingID uuid.UUID
	err = s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) OR LOWER(email) = LOWER($2)`, req.Username, req.Email).Scan(&existingID)
	if err == nil {
		jsonError(c, http.StatusConflict, ErrUserExists, "Username or email already exists")
		return
	} else if err != sql.ErrNoRows {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash password"})
		return
	}

	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not create user"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	var adminCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin = TRUE`).Scan(&adminCount); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not check admin status"})
		return
	}
	if adminCount != 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "Registration disabled after initial setup"})
		return
	}

	user := models.User{
		ID:       uuid.New(),
		Username: req.Username,
		Email:    req.Email,
		IsAdmin:  true,
	}
	_, err = tx.Exec(
		"INSERT INTO users (id, username, email, password_hash, is_admin) VALUES ($1, $2, $3, $4, $5)",
		user.ID, user.Username, user.Email, string(hashedPassword), true,
	)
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
	c.JSON(http.StatusCreated, session)
}

// Compared for a name without an account, so the answer takes as long as one for a wrong password
var unknownAccountHash = sync.OnceValue(func() []byte {
	hash, _ := bcrypt.GenerateFromPassword([]byte(uuid.NewString()), bcrypt.DefaultCost)
	return hash
})

func (s *Server) login(c *gin.Context) {
	if !loginLimiter.allow("login:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many login attempts, try again later")
		return
	}

	var req LoginRequest
	if !bindJSON(c, &req) {
		return
	}
	identifier := strings.TrimSpace(req.Username)
	if identifier == "" || req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Enter your username and password"})
		return
	}
	if len(identifier) > 255 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This username is too long"})
		return
	}
	known, knownErr := s.loginAccountByIdentifier(identifier)
	attemptKey := "account:" + strings.ToLower(identifier)
	if knownErr == nil {
		attemptKey = passwordAttemptKey(known.user.ID)
	}
	if passwordFailures.exhausted(attemptKey) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many login attempts, try again later")
		return
	}

	if provider, ok := plugins.PasswordAuthProvider(); ok && !req.Local {
		identity, err := provider.Authenticate(identifier, req.Password)
		switch {
		case err == nil:
			passwordFailures.forget(attemptKey)
			s.finishDirectoryLogin(c, provider.PluginID, *identity, req.TOTPCode)
			return
		case errors.Is(err, plugins.ErrAuthRejected):
			passwordFailures.allow(attemptKey)
			if knownErr == nil {
				s.recordSignIn(c, known.user.ID, signInMethodDirectory, false)
			}
			jsonError(c, http.StatusUnauthorized, ErrInvalidCredentials, "Invalid credentials")
			return
		case errors.Is(err, plugins.ErrAuthUnknownUser):
			// Names the directory does not know may still be local accounts, reached this way by a client without the switch
		default:
			jsonError(c, http.StatusServiceUnavailable, ErrDirectoryUnavailable, "Could not reach the directory")
			return
		}
	}

	account, err := known, knownErr
	if err == sql.ErrNoRows {
		_ = bcrypt.CompareHashAndPassword(unknownAccountHash(), []byte(req.Password))
		passwordFailures.allow(attemptKey)
		jsonError(c, http.StatusUnauthorized, ErrInvalidCredentials, "Invalid credentials")
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	if account.authProvider != "" {
		s.recordSignIn(c, account.user.ID, signInMethodPassword, false)
		jsonError(c, http.StatusForbidden, ErrDirectoryAccount, "This account signs in through the directory")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(account.passwordHash), []byte(req.Password)); err != nil {
		passwordFailures.allow(attemptKey)
		s.recordSignIn(c, account.user.ID, signInMethodPassword, false)
		jsonError(c, http.StatusUnauthorized, ErrInvalidCredentials, "Invalid credentials")
		return
	}
	passwordFailures.forget(attemptKey)
	s.finishLogin(c, account, signInMethodPassword, req.TOTPCode, nil)
}

// Lock and second-factor checks every sign-in shares, true when a session was issued. The sync callback runs only after both passed
func (s *Server) finishLogin(c *gin.Context, account loginAccount, method, totpCode string, sync func(loginAccount) (loginAccount, error)) bool {
	if account.locked {
		jsonError(c, http.StatusForbidden, ErrAccountLocked, "This account is locked. An administrator can unlock it")
		return false
	}
	user := account.user
	if account.totpEnabled {
		if totpCode == "" {
			c.JSON(http.StatusOK, gin.H{"two_factor_required": true})
			return false
		}
		if !totpLimiter.allow("login-totp:" + user.ID.String()) {
			jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many authentication attempts, try again later", gin.H{"two_factor_required": true})
			return false
		}
		secret, secErr := s.userTOTPSecret(user.ID)
		if secErr != nil || secret == "" || !totp.Validate(totpCode, secret) {
			s.recordSignIn(c, user.ID, signInMethodTOTP, false)
			jsonError(c, http.StatusUnauthorized, ErrInvalidAuthCode, "Invalid authentication code", gin.H{"two_factor_required": true})
			return false
		}
		if method == signInMethodPassword {
			method = signInMethodTOTP
		}
	}
	if sync != nil {
		synced, err := sync(account)
		if err != nil {
			s.answerDirectoryError(c, err)
			return false
		}
		account = synced
	}

	tx, err := accountTransaction(c.Request.Context(), s.db)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not generate token"})
		return false
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanLoginAccount(tx.QueryRow(`SELECT `+loginAccountColumns+` FROM users WHERE id = $1`, user.ID))
	if err != nil || current.locked || current.passwordHash != account.passwordHash || current.authProvider != account.authProvider || current.totpEnabled != account.totpEnabled {
		jsonError(c, http.StatusUnauthorized, ErrInvalidCredentials, "Account changed, sign in again")
		return false
	}
	session, err := s.issueSession(c.Request.Context(), tx, current.user, loginDeviceID(c))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not generate token"})
		return false
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not generate token"})
		return false
	}
	s.recordSignIn(c, user.ID, method, true)
	s.recordDevice(c, user.ID, deviceIdentity{})
	c.JSON(http.StatusOK, session)
	return true
}

// Secrets are the proof of possession, so an expired access JWT does not prevent sign-out
func (s *Server) logout(c *gin.Context) {
	if !loginLimiter.allow("logout:" + clientKey(c)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var req struct {
		RefreshToken string `json:"refresh_token"`
		DeviceToken  string `json:"device_token"`
	}
	_ = c.ShouldBindJSON(&req)
	ctx := c.Request.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not end session"})
		return
	}
	defer func() { _ = tx.Rollback() }()
	if strings.HasPrefix(req.RefreshToken, refreshTokenPrefix) {
		chain, err := s.refreshTokenChain(ctx, tx, req.RefreshToken)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not end session"})
			return
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE id = $1`, chain); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not end session"})
			return
		}
	}
	if strings.HasPrefix(req.DeviceToken, deviceTokenPrefix) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM device_tokens WHERE token_hash = $1`, sha256Hex(req.DeviceToken)); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not revoke device token"})
			return
		}
	}
	access := authorizationToken(c)
	if _, claims, ok := s.sessionTokenUser(access); ok {
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE id = $1`, sessionIDFromClaims(claims)); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not end session"})
			return
		}
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not end session"})
		return
	}
	// The answer stays the same for a token the server never issued
	c.JSON(http.StatusOK, gin.H{"message": "Logged out successfully"})
}

// The API takes credentials from the header only, so a session token never lands in a URL or an access log
func authorizationToken(c *gin.Context) string {
	return strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
}

// Media elements and image tags cannot set headers, so these scoped routes also read the URL token
func bearerToken(c *gin.Context) string {
	if token := c.Query("token"); token != "" {
		return token
	}
	return authorizationToken(c)
}

func (s *Server) requireAuth(c *gin.Context) {
	if !s.authenticateContext(c) {
		return
	}
	c.Next()
}

// Session, stream and asset tokens are all HS256 with an expiry and differ only in their claims
func (s *Server) parseJWT(tokenString string, claims jwt.Claims) bool {
	token, err := jwt.ParseWithClaims(tokenString, claims, func(*jwt.Token) (any, error) {
		return []byte(s.config.JWTSecret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	return err == nil && token.Valid
}

// Stream and asset tokens carry a user id too and travel in URLs, so only a session JWT is accepted here
func (s *Server) sessionTokenUser(tokenString string) (uuid.UUID, jwt.MapClaims, bool) {
	claims := jwt.MapClaims{}
	if !s.parseJWT(tokenString, claims) {
		return uuid.Nil, nil, false
	}
	if _, scoped := claims["purpose"]; scoped || claims["file_id"] != nil {
		return uuid.Nil, nil, false
	}
	userIDStr, ok := claims["user_id"].(string)
	if !ok {
		return uuid.Nil, nil, false
	}
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return uuid.Nil, nil, false
	}
	sessionID := sessionIDFromClaims(claims)
	if sessionID == uuid.Nil {
		return uuid.Nil, nil, false
	}
	var deviceID string
	if err := s.db.QueryRow(`SELECT device_id FROM auth_sessions WHERE id = $1 AND user_id = $2 AND expires_at > $3`, sessionID, userID, time.Now()).Scan(&deviceID); err != nil {
		return uuid.Nil, nil, false
	}
	claims["device_id"] = deviceID
	return userID, claims, true
}

func (s *Server) authenticateContext(c *gin.Context) bool {
	tokenString := authorizationToken(c)
	if tokenString == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Authorization header required"})
		c.Abort()
		return false
	}

	if strings.HasPrefix(tokenString, deviceTokenPrefix) {
		return s.authenticateDeviceToken(c, tokenString)
	}

	userID, claims, ok := s.sessionTokenUser(tokenString)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		c.Abort()
		return false
	}
	userIDStr := userID.String()

	// Read from the database so a demotion or lock takes effect before the 24h token expires
	var isAdmin, locked bool
	if err := s.db.QueryRow(`SELECT is_admin, locked FROM users WHERE id = $1`, userID).Scan(&isAdmin, &locked); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		c.Abort()
		return false
	}
	if locked {
		c.JSON(http.StatusForbidden, gin.H{"error": "Account is locked"})
		c.Abort()
		return false
	}

	c.Set("user_id", userIDStr)
	c.Set("username", fmt.Sprint(claims["username"]))
	c.Set("is_admin", isAdmin)
	c.Set("session_id", sessionIDFromClaims(claims).String())
	deviceID, _ := claims["device_id"].(string)
	c.Set("device_id", deviceID)
	c.Set("kids_mode_active", s.deviceKidsModeActive(deviceID, userID))
	s.recordDevice(c, userID, deviceIdentity{})
	return true
}

func (s *Server) requireAdmin(c *gin.Context) {
	if _, exists := c.Get("user_id"); !exists {
		if !s.authenticateContext(c) {
			return
		}
	}
	isAdmin, _ := c.Get("is_admin")
	if adminBool, ok := isAdmin.(bool); !ok || !adminBool {
		c.JSON(http.StatusForbidden, gin.H{"error": "Admin access required"})
		c.Abort()
		return
	}
	c.Next()
}

func (s *Server) adminExists() (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE is_admin = TRUE").Scan(&count)
	return count > 0, err
}

func (s *Server) authStatus(c *gin.Context) {
	exists, err := s.adminExists()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not check setup status"})
		return
	}
	settings := s.currentServerSettings()
	ssoActive := plugins.SSOActive()
	c.JSON(http.StatusOK, gin.H{
		"needs_setup":                 !exists,
		"default_language":            settings.DefaultLanguage,
		"default_theme":               settings.DefaultTheme,
		"timezone":                    settings.Timezone,
		"hour_format":                 settings.HourFormat,
		"allow_self_registration":     settings.AllowSelfRegistration && !ssoActive,
		"require_registration_secret": settings.RequireRegistrationSecret,
		"password_reset_available":    s.passwordResetAvailable() && !ssoActive,
		"sso":                         s.ssoStatus(c),
	})
}
