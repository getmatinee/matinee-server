// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Mail outbox. Requests only store the message, and one worker delivers it with a retry ladder

package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/getmatinee/matinee-server/internal/email"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	mailStatusPending = "pending"
	mailStatusSent    = "sent"
	mailStatusFailed  = "failed"
	mailMaxAttempts   = 8
	mailQueuePageSize = 50
)

var errMailNotConfigured = errors.New("outbound email is not configured")

// Ends at six hours, so eight attempts cover about a day of SMTP outage
func mailRetryDelay(attempts int) time.Duration {
	ladder := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}
	if attempts >= 1 && attempts <= len(ladder) {
		return ladder[attempts-1]
	}
	return 6 * time.Hour
}

// Account language when the catalog carries it, the server default otherwise
func (s *Server) userMailLanguage(userID uuid.UUID) string {
	var lang sql.NullString
	_ = s.db.QueryRowContext(s.bgCtx(), `SELECT ui_language FROM users WHERE id = $1`, userID).Scan(&lang)
	return s.mailLanguage(lang.String)
}

func (s *Server) mailLanguage(candidate string) string {
	return email.PickLanguage(candidate, s.currentServerSettings().DefaultLanguage)
}

func (s *Server) mailConfigured() bool {
	settings, err := s.fetchEmailSettingsFromDB()
	return err == nil && settings.Enabled && settings.SMTPPassword != ""
}

// The configuration check stays synchronous so a caller can tell the user right away that no mail will leave
func (s *Server) queueMail(to string, msg email.Message) error {
	if !s.mailConfigured() {
		return errMailNotConfigured
	}
	_, err := s.db.ExecContext(s.bgCtx(), `
		INSERT INTO email_outbox (recipient, subject, body_text, body_html)
		VALUES ($1, $2, $3, $4)
	`, to, msg.Subject, msg.Text, msg.HTML)
	if err != nil {
		return err
	}
	s.kickMailWorker()
	return nil
}

func (s *Server) kickMailWorker() {
	if s.mailKick == nil {
		return
	}
	select {
	case s.mailKick <- struct{}{}:
	default:
	}
}

// One goroutine owns delivery, so no row needs a claim clause
func (s *Server) startMailWorker() {
	s.mailKick = make(chan struct{}, 1)
	s.startBackground(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.bgCtx().Done():
				return
			case <-s.mailKick:
			case <-ticker.C:
			}
			s.deliverPendingMail()
		}
	})
}

type outboxRow struct {
	id       uuid.UUID
	to       string
	subject  string
	text     string
	html     string
	attempts int
}

func (s *Server) deliverPendingMail() {
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT id, recipient, subject, body_text, body_html, attempts
		FROM email_outbox
		WHERE status = $1 AND next_attempt_at <= NOW()
		ORDER BY created_at
		LIMIT 20
	`, mailStatusPending)
	if err != nil {
		return
	}
	var due []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.id, &r.to, &r.subject, &r.text, &r.html, &r.attempts); err != nil {
			s.logDebug("mail queue: skipped a row that failed to scan: %v", err)
			continue
		}
		due = append(due, r)
	}
	_ = rows.Err()
	rows.Close()
	if len(due) == 0 {
		return
	}

	settings, err := s.fetchEmailSettingsFromDB()
	if err == nil && !settings.Enabled {
		err = errMailNotConfigured
	}
	var password string
	if err == nil {
		password, err = s.emailPasswordPlain()
	}
	for _, r := range due {
		if s.bgCtx().Err() != nil {
			return
		}
		sendErr := err
		if sendErr == nil {
			sendErr = email.SendMail(s.bgCtx(), settings, password, r.to, r.subject, r.text, r.html)
		}
		s.recordMailAttempt(r, sendErr)
	}
}

func (s *Server) recordMailAttempt(r outboxRow, sendErr error) {
	defer s.refreshMailProblem()
	attempts := r.attempts + 1
	if sendErr == nil {
		_, _ = s.db.ExecContext(s.bgCtx(), `
			UPDATE email_outbox SET status = $2, attempts = $3, last_error = '', sent_at = NOW() WHERE id = $1
		`, r.id, mailStatusSent, attempts)
		return
	}
	if attempts >= mailMaxAttempts {
		_, _ = s.db.ExecContext(s.bgCtx(), `
			UPDATE email_outbox SET status = $2, attempts = $3, last_error = $4 WHERE id = $1
		`, r.id, mailStatusFailed, attempts, sendErr.Error())
		s.alertCoded("error", fmt.Sprintf("Could not deliver the email to %s after %d attempts. %s", r.to, attempts, sendErr.Error()),
			"alerts.mailDeliveryFailed", map[string]string{"recipient": r.to})
		return
	}
	_, _ = s.db.ExecContext(s.bgCtx(), `
		UPDATE email_outbox SET attempts = $2, last_error = $3, next_attempt_at = $4 WHERE id = $1
	`, r.id, attempts, sendErr.Error(), time.Now().Add(mailRetryDelay(attempts)))
}

type outboxEntry struct {
	ID            uuid.UUID  `json:"id"`
	Recipient     string     `json:"recipient"`
	Subject       string     `json:"subject"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error,omitempty"`
	NextAttemptAt time.Time  `json:"next_attempt_at"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// Totals span the whole table so the admin sees a backlog the page cannot hold
func (s *Server) listMailQueue(c *gin.Context) {
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT id, recipient, subject, status, attempts, last_error, next_attempt_at, sent_at, created_at
		FROM email_outbox
		ORDER BY created_at DESC
		LIMIT $1
	`, mailQueuePageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read the mail queue"})
		return
	}
	defer rows.Close()
	entries := []outboxEntry{}
	for rows.Next() {
		var e outboxEntry
		var sentAt sql.NullTime
		if err := rows.Scan(&e.ID, &e.Recipient, &e.Subject, &e.Status, &e.Attempts, &e.LastError, &e.NextAttemptAt, &sentAt, &e.CreatedAt); err != nil {
			s.logDebug("mail queue: skipped a row that failed to scan: %v", err)
			continue
		}
		if sentAt.Valid {
			e.SentAt = &sentAt.Time
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read the mail queue"})
		return
	}
	var pending, failed int
	_ = s.db.QueryRowContext(s.bgCtx(), `SELECT COUNT(*) FROM email_outbox WHERE status = $1`, mailStatusPending).Scan(&pending)
	_ = s.db.QueryRowContext(s.bgCtx(), `SELECT COUNT(*) FROM email_outbox WHERE status = $1`, mailStatusFailed).Scan(&failed)
	c.JSON(http.StatusOK, gin.H{"entries": entries, "pending": pending, "failed": failed})
}

func (s *Server) retryMailQueueEntry(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid queue entry"})
		return
	}
	res, err := s.db.ExecContext(s.bgCtx(), `
		UPDATE email_outbox SET status = $2, attempts = 0, last_error = '', next_attempt_at = NOW()
		WHERE id = $1 AND status <> $3
	`, id, mailStatusPending, mailStatusSent)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update the queue entry"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Queue entry not found"})
		return
	}
	s.refreshMailProblem()
	s.kickMailWorker()
	c.JSON(http.StatusOK, gin.H{"status": mailStatusPending})
}

func (s *Server) deleteMailQueueEntry(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid queue entry"})
		return
	}
	res, err := s.db.ExecContext(s.bgCtx(), `DELETE FROM email_outbox WHERE id = $1`, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete the queue entry"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Queue entry not found"})
		return
	}
	s.refreshMailProblem()
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}
