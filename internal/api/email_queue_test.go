// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the outbox retry ladder, the point where a message is given up and the admin queue actions

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/email"
	"github.com/google/uuid"
)

func TestRetryLadderEndsAtSixHours(t *testing.T) {
	for _, tc := range []struct {
		attempts int
		want     time.Duration
	}{{1, time.Minute}, {2, 5 * time.Minute}, {4, time.Hour}, {5, 6 * time.Hour}, {20, 6 * time.Hour}} {
		if got := mailRetryDelay(tc.attempts); got != tc.want {
			t.Errorf("after %d attempts the delay is %s, want %s", tc.attempts, got, tc.want)
		}
	}
}

func TestFailedSendsRetryUntilGivenUp(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	if err := f.server.queueMail("late@example.test", email.SMTPCheck("en", "Matinee")); err != nil {
		t.Fatal(err)
	}
	var row outboxRow
	if err := f.db.QueryRow(`SELECT id, recipient, subject, body_text, body_html, attempts FROM email_outbox`).
		Scan(&row.id, &row.to, &row.subject, &row.text, &row.html, &row.attempts); err != nil {
		t.Fatal(err)
	}

	f.server.recordMailAttempt(row, errors.New("connection refused"))
	var status, lastError string
	var attempts int
	var next time.Time
	_ = f.db.QueryRow(`SELECT status, attempts, last_error, next_attempt_at FROM email_outbox WHERE id = $1`, row.id).
		Scan(&status, &attempts, &lastError, &next)
	if status != mailStatusPending || attempts != 1 || lastError != "connection refused" || next.Before(time.Now().Add(50*time.Second)) {
		t.Errorf("after one failure: status %s, attempts %d, error %q, next %s", status, attempts, lastError, next)
	}

	row.attempts = mailMaxAttempts - 1
	f.server.recordMailAttempt(row, errors.New("still refused"))
	_ = f.db.QueryRow(`SELECT status, attempts FROM email_outbox WHERE id = $1`, row.id).Scan(&status, &attempts)
	if status != mailStatusFailed || attempts != mailMaxAttempts {
		t.Errorf("after the last attempt: status %s, attempts %d", status, attempts)
	}

	rec := f.do(t, http.MethodPost, "/api/settings/email/queue/"+row.id.String()+"/retry", "", f.adminToken, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry answered %d: %s", rec.Code, rec.Body.String())
	}
	_ = f.db.QueryRow(`SELECT status, attempts FROM email_outbox WHERE id = $1`, row.id).Scan(&status, &attempts)
	if status != mailStatusPending || attempts != 0 {
		t.Errorf("after the retry: status %s, attempts %d", status, attempts)
	}

	f.server.recordMailAttempt(outboxRow{id: row.id, to: row.to}, nil)
	var sent bool
	_ = f.db.QueryRow(`SELECT status = $2 AND sent_at IS NOT NULL FROM email_outbox WHERE id = $1`, row.id, mailStatusSent).Scan(&sent)
	if !sent {
		t.Error("a delivered message is not marked sent")
	}
	if code := f.do(t, http.MethodPost, "/api/settings/email/queue/"+row.id.String()+"/retry", "", f.adminToken, false).Code; code != http.StatusNotFound {
		t.Errorf("retrying a sent message answered %d, want 404", code)
	}
}

func TestQueueListingCountsTheBacklog(t *testing.T) {
	f := newAuthzFixture(t)
	f.enableMail(t)
	for _, to := range []string{"a@example.test", "b@example.test"} {
		if err := f.server.queueMail(to, email.SMTPCheck("en", "Matinee")); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE email_outbox SET status = $1 WHERE recipient = 'b@example.test'`, mailStatusFailed)

	rec := f.do(t, http.MethodGet, "/api/settings/email/queue", "", f.adminToken, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("listing answered %d", rec.Code)
	}
	var body struct {
		Entries []outboxEntry `json:"entries"`
		Pending int           `json:"pending"`
		Failed  int           `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Entries) != 2 || body.Pending != 1 || body.Failed != 1 {
		t.Errorf("listing = %d entries, %d pending, %d failed", len(body.Entries), body.Pending, body.Failed)
	}
	if code := f.do(t, http.MethodGet, "/api/settings/email/queue", "", f.viewerToken, false).Code; code != http.StatusForbidden {
		t.Errorf("a plain user read the queue with %d", code)
	}
	if code := f.do(t, http.MethodDelete, "/api/settings/email/queue/"+body.Entries[0].ID.String(), "", f.adminToken, false).Code; code != http.StatusOK {
		t.Errorf("delete answered %d", code)
	}
	if code := f.do(t, http.MethodDelete, "/api/settings/email/queue/"+uuid.NewString(), "", f.adminToken, false).Code; code != http.StatusNotFound {
		t.Errorf("deleting an unknown entry answered %d", code)
	}
}

func TestQueueRefusesMailWhenNothingIsConfigured(t *testing.T) {
	f := newAuthzFixture(t)
	if err := f.server.queueMail("x@example.test", email.SMTPCheck("en", "Matinee")); !errors.Is(err, errMailNotConfigured) {
		t.Errorf("queueMail without a sender returned %v", err)
	}
}
