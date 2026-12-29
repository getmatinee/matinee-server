// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin SMTP email settings, covering storage, validation and the SMTP check

package api

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/getmatinee/matinee-server/internal/email"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/secret"
	"github.com/gin-gonic/gin"
)

var (
	smtpHostPattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)
	emailPattern    = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
)

type emailSettingsResponse struct {
	models.EmailSettings
	PasswordConfigured bool `json:"password_configured"`
}

type emailSettingsUpdate struct {
	models.EmailSettings
	SMTPPassword secretField `json:"smtp_password"`
}

// The plain password a request carries, or empty when it sent nothing usable
func (u emailSettingsUpdate) plainPassword() string {
	return resolveSecretField(u.SMTPPassword.present, u.SMTPPassword.value, "")
}

func defaultEmailSettings() models.EmailSettings {
	return models.EmailSettings{
		SMTPPort:    587,
		UseStartTLS: true,
	}
}

func normalizeEmailSettings(s models.EmailSettings) models.EmailSettings {
	if s.SMTPPort == 0 {
		s.SMTPPort = 587
	}
	return s
}

func (s *Server) getEmailSettingsHandler(c *gin.Context) {
	settings, err := s.fetchEmailSettingsFromDB()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load email settings"})
		return
	}
	c.JSON(http.StatusOK, emailSettingsResponse{
		EmailSettings:      settings,
		PasswordConfigured: settings.SMTPPassword != "",
	})
}

func (s *Server) updateEmailSettingsHandler(c *gin.Context) {
	var payload emailSettingsUpdate
	if !bindJSON(c, &payload) {
		return
	}
	current, err := s.fetchEmailSettingsFromDB()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load current settings"})
		return
	}
	settings := normalizeEmailSettings(payload.EmailSettings)
	settings.SMTPPassword = current.SMTPPassword
	cleared := clearsSecret(payload.SMTPPassword.present, payload.SMTPPassword.value)
	if cleared {
		settings.SMTPPassword = ""
	}
	submitted := payload.plainPassword()
	if submitted != "" {
		encrypted, err := secret.Seal(submitted, s.config.JWTSecret)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not encrypt password"})
			return
		}
		settings.SMTPPassword = encrypted
	}

	passwordPlain, err := resolveSMTPPassword(submitted, settings.SMTPPassword, s.config.JWTSecret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not decrypt SMTP password"})
		return
	}

	validationErr := validateEmailSettings(settings, passwordPlain)
	if validationErr != nil {
		// Removing the password is deliberate, so sending switches off rather than the write being refused
		clearedThePassword := cleared && errors.Is(validationErr, errSMTPPasswordRequired)
		if payload.Enabled && !clearedThePassword {
			c.JSON(http.StatusBadRequest, gin.H{"error": validationErr.Error()})
			return
		}
		if settings.SMTPPassword == "" && !cleared {
			c.JSON(http.StatusBadRequest, gin.H{"error": "SMTP password is required"})
			return
		}
		settings.Enabled = false
	} else {
		settings.Enabled = true
	}

	if err := s.persistEmailSettings(settings); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save email settings"})
		return
	}
	s.refreshMailProblem()
	c.JSON(http.StatusOK, emailSettingsResponse{
		EmailSettings:      settings,
		PasswordConfigured: settings.SMTPPassword != "",
	})
}

func (s *Server) testEmailSettingsHandler(c *gin.Context) {
	parsedUserID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var adminEmail string
	err := s.db.QueryRow(`SELECT email FROM users WHERE id = $1 AND is_admin = TRUE`, parsedUserID).Scan(&adminEmail)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusForbidden, gin.H{"error": "Admin access required"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load admin email"})
		return
	}

	stored, err := s.fetchEmailSettingsFromDB()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load email settings"})
		return
	}

	var payload emailSettingsUpdate
	bodyUsed := false
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&payload); err != nil {
			if !errors.Is(err, io.EOF) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
				return
			}
		} else {
			bodyUsed = true
		}
	}

	settings := stored
	if bodyUsed {
		settings = normalizeEmailSettings(payload.EmailSettings)
	}
	settings.Enabled = true

	password, err := resolveSMTPPassword(payload.plainPassword(), stored.SMTPPassword, s.config.JWTSecret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not decrypt SMTP password"})
		return
	}
	if err := validateEmailSettings(settings, password); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// The check answers the admin directly, so it is the one mail that bypasses the outbox
	msg := email.SMTPCheck(s.userMailLanguage(parsedUserID), s.instanceDisplayName())
	if err := email.SendMail(c.Request.Context(), settings, password, adminEmail, msg.Subject, msg.Text, msg.HTML); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Test email sent", "to": adminEmail})
}

func resolveSMTPPassword(provided, storedEncrypted, jwtSecret string) (string, error) {
	if provided != "" {
		if len(provided) > 512 {
			return "", errors.New("SMTP password is too long")
		}
		return provided, nil
	}
	if storedEncrypted == "" {
		return "", nil
	}
	return secret.Open(storedEncrypted, jwtSecret)
}

// The one validation failure a deliberate clear is allowed to cause, which then switches sending off
var errSMTPPasswordRequired = errors.New("SMTP password is required")

func validateEmailSettings(settings models.EmailSettings, password string) error {
	host := strings.TrimSpace(settings.SMTPHost)
	if host == "" {
		return errors.New("SMTP host is required")
	}
	if len(host) > 253 || strings.ContainsAny(host, " \t\r\n") || !smtpHostPattern.MatchString(host) {
		return errors.New("SMTP host is invalid")
	}
	if settings.SMTPPort < 1 || settings.SMTPPort > 65535 {
		return errors.New("SMTP port must be between 1 and 65535")
	}
	username := strings.TrimSpace(settings.SMTPUsername)
	if username == "" {
		return errors.New("SMTP username is required")
	}
	if len(username) > 320 || strings.ContainsAny(username, "\r\n") {
		return errors.New("SMTP username is invalid")
	}
	fromEmail := strings.TrimSpace(settings.FromEmail)
	if fromEmail == "" {
		fromEmail = username
	}
	if len(fromEmail) > 320 || !emailPattern.MatchString(fromEmail) {
		return errors.New("from email is required")
	}
	if len(settings.FromName) > 128 || strings.ContainsAny(settings.FromName, "\r\n") {
		return errors.New("from name is invalid")
	}
	if password == "" {
		return errSMTPPasswordRequired
	}
	return nil
}

// models.EmailSettings hides SMTPPassword from API responses with `json:"-"`, which would keep it out of the database too
type emailSettingsStore struct {
	Enabled      bool   `json:"enabled"`
	SMTPHost     string `json:"smtp_host"`
	SMTPPort     int    `json:"smtp_port"`
	SMTPUsername string `json:"smtp_username"`
	SMTPPassword string `json:"smtp_password"`
	FromEmail    string `json:"from_email"`
	FromName     string `json:"from_name"`
	UseStartTLS  bool   `json:"use_starttls"`
}

func emailStoreFrom(settings models.EmailSettings) emailSettingsStore {
	return emailSettingsStore{
		Enabled:      settings.Enabled,
		SMTPHost:     settings.SMTPHost,
		SMTPPort:     settings.SMTPPort,
		SMTPUsername: settings.SMTPUsername,
		SMTPPassword: settings.SMTPPassword,
		FromEmail:    settings.FromEmail,
		FromName:     settings.FromName,
		UseStartTLS:  settings.UseStartTLS,
	}
}

func (stored emailSettingsStore) toSettings() models.EmailSettings {
	return models.EmailSettings{
		Enabled:      stored.Enabled,
		SMTPHost:     stored.SMTPHost,
		SMTPPort:     stored.SMTPPort,
		SMTPUsername: stored.SMTPUsername,
		SMTPPassword: stored.SMTPPassword,
		FromEmail:    stored.FromEmail,
		FromName:     stored.FromName,
		UseStartTLS:  stored.UseStartTLS,
	}
}

func (s *Server) fetchEmailSettingsFromDB() (models.EmailSettings, error) {
	return cachedAppSetting(&s.emailSettings, func() (models.EmailSettings, error) {
		stored, err := loadAppSetting(s.db, "email", emailStoreFrom(defaultEmailSettings()))
		if err != nil {
			return models.EmailSettings{}, err
		}
		return normalizeEmailSettings(stored.toSettings()), nil
	})
}

func (s *Server) persistEmailSettings(settings models.EmailSettings) error {
	if err := saveAppSetting(s.db, "email", emailStoreFrom(settings)); err != nil {
		return err
	}
	s.emailSettings.set(normalizeEmailSettings(settings))
	return nil
}

func (s *Server) emailPasswordPlain() (string, error) {
	settings, err := s.fetchEmailSettingsFromDB()
	if err != nil {
		return "", err
	}
	return secret.Open(settings.SMTPPassword, s.config.JWTSecret)
}

func (s *Server) sendRegistrationEmail(to, lang, pin, verifyURL string) error {
	msg := email.RegistrationVerification(lang, s.instanceDisplayName(), pin, verifyURL)
	return s.queueMail(to, msg)
}
