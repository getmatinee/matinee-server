// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package email sends SMTP mail over implicit TLS, STARTTLS, or plain connection
package email

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strings"
	"time"
	"unicode"

	"github.com/getmatinee/matinee-server/internal/models"
)

const smtpDialTimeout = 15 * time.Second

func SendMail(ctx context.Context, settings models.EmailSettings, password, to, subject, bodyText, bodyHTML string) error {
	if !settings.Enabled {
		return errors.New("email delivery is disabled")
	}
	if settings.SMTPHost == "" || settings.SMTPPort == 0 {
		return errors.New("SMTP host and port are required")
	}
	from := settings.FromEmail
	if from == "" {
		from = settings.SMTPUsername
	}
	if from == "" {
		return errors.New("from email is required")
	}

	boundary := "matinee-mail-boundary"
	msg := buildMessage(settings.FromName, from, to, subject, bodyText, bodyHTML, boundary)

	addr := fmt.Sprintf("%s:%d", settings.SMTPHost, settings.SMTPPort)
	auth := newLoginAuth(settings.SMTPUsername, password)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	var conn net.Conn
	var err error
	if settings.SMTPPort == 465 {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: settings.SMTPHost}}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	client, err := smtp.NewClient(conn, settings.SMTPHost)
	if err != nil {
		return err
	}
	defer client.Close()
	if settings.SMTPPort != 465 && settings.UseStartTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("SMTP server does not support STARTTLS")
		}
		if err := client.StartTLS(&tls.Config{ServerName: settings.SMTPHost}); err != nil {
			return err
		}
	}
	return sendWithClient(client, auth, from, []string{to}, msg)
}

func buildMessage(fromName, fromEmail, to, subject, bodyText, bodyHTML, boundary string) []byte {
	var msg strings.Builder
	fromHeader := formatAddressHeader(fromName, fromEmail)
	writeHeader := func(name, value string) {
		msg.WriteString(name)
		msg.WriteString(": ")
		msg.WriteString(value)
		msg.WriteString("\r\n")
	}
	writeHeader("From", fromHeader)
	writeHeader("To", sanitizeHeader(to))
	writeHeader("Date", time.Now().Format(time.RFC1123Z))
	writeHeader("Subject", encodeHeaderValue(subject))
	writeHeader("Message-ID", generateMessageID(fromEmail))
	writeHeader("Reply-To", fromHeader)
	msg.WriteString("MIME-Version: 1.0\r\n")
	if bodyHTML != "" {
		fmt.Fprintf(&msg, "Content-Type: multipart/alternative; boundary=%s\r\n", boundary)
		msg.WriteString("\r\n")
		fmt.Fprintf(&msg, "--%s\r\n", boundary)
		msg.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		msg.WriteString(qpEncode(bodyText))
		msg.WriteString("\r\n")
		fmt.Fprintf(&msg, "--%s\r\n", boundary)
		msg.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
		msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		msg.WriteString(qpEncode(bodyHTML))
		msg.WriteString("\r\n")
		fmt.Fprintf(&msg, "--%s--\r\n", boundary)
	} else {
		msg.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		msg.WriteString(qpEncode(bodyText))
	}
	return []byte(msg.String())
}

func qpEncode(s string) string {
	var buf strings.Builder
	w := quotedprintable.NewWriter(&buf)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return buf.String()
}

func sanitizeHeader(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(v)
}

func generateMessageID(fromEmail string) string {
	idBytes := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, idBytes); err != nil {
		idBytes = fmt.Appendf(nil, "%d", time.Now().UnixNano())
	}
	domain := domainFromEmail(fromEmail)
	return fmt.Sprintf("<%s@%s>", hex.EncodeToString(idBytes), domain)
}

func domainFromEmail(email string) string {
	parts := strings.Split(strings.TrimSpace(email), "@")
	if len(parts) == 2 && parts[1] != "" {
		return parts[1]
	}
	return "localhost"
}

func encodeHeaderValue(value string) string {
	if needsMIMEEncoding(value) {
		return mime.QEncoding.Encode("UTF-8", value)
	}
	return value
}

func needsMIMEEncoding(value string) bool {
	for _, r := range value {
		if r > unicode.MaxASCII || r == '\r' || r == '\n' {
			return true
		}
	}
	return false
}

func formatAddressHeader(name, email string) string {
	if name == "" {
		return email
	}
	encodedName := encodeHeaderValue(name)
	return fmt.Sprintf("%s <%s>", encodedName, email)
}

func sendWithClient(client *smtp.Client, auth smtp.Auth, from string, to []string, msg []byte) error {
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
}

type loginAuth struct {
	username string
	password string
	step     int
}

func newLoginAuth(username, password string) smtp.Auth {
	return &loginAuth{username: username, password: password}
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	a.step = 0
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	default:
		return nil, errors.New("unexpected SMTP LOGIN challenge")
	}
}
