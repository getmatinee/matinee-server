// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// SMTP cancellation must interrupt a server that accepts a connection but never sends its greeting

package email

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
)

func TestSendMailCancellationClosesStalledConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- SendMail(ctx, models.EmailSettings{
			Enabled: true, SMTPHost: "127.0.0.1", SMTPPort: listener.Addr().(*net.TCPAddr).Port,
			FromEmail: "sender@example.test",
		}, "", "recipient@example.test", "Test", "Test", "")
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("cancelled delivery succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP greeting blocked cancellation")
	}
}
