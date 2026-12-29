// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the executable's failure status and database cleanup using private state

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerProcess(t *testing.T) {
	if os.Getenv("MATINEE_TEST_SERVER_PROCESS") != "1" {
		return
	}
	main()
	os.Exit(0)
}

func TestInvalidSigningSecretExitsBeforeOpeningDatabase(t *testing.T) {
	for _, secret := range []string{"", "short", "dev-only-secret-change-me-please-32bytes"} {
		t.Run(secret, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "test.db")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerProcess$")
			cmd.Env = []string{
				"MATINEE_TEST_SERVER_PROCESS=1", "JWT_SECRET=" + secret, "PORT=0",
				"DATABASE_URL=sqlite://" + dbPath,
				"MEDIA_PATH=" + root, "METADATA_CACHE_PATH=" + filepath.Join(root, "metadata"),
				"HLS_CACHE_PATH=" + filepath.Join(root, "hls"), "BRANDING_PATH=" + filepath.Join(root, "branding"),
				"PLUGINS_PATH=" + filepath.Join(root, "plugins"), "TRANSCODE_HW_PROBE=off",
			}
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("exit = %v, want status 1\n%s", err, output)
			}
			if !strings.Contains(string(output), "JWT_SECRET") {
				t.Fatalf("missing configuration error\n%s", output)
			}
			if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
				t.Fatalf("database opened before configuration validation: %v", err)
			}
		})
	}
}

func TestListenerFailureExitsUnsuccessfullyAfterCleanup(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dbPath := filepath.Join(root, "test.db")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerProcess$")
	cmd.Env = []string{
		"MATINEE_TEST_SERVER_PROCESS=1", "GIN_MODE=release", "PORT=" + port,
		"DATABASE_URL=sqlite://" + dbPath, "JWT_SECRET=server-process-test-secret-with-at-least-32-bytes",
		"MEDIA_PATH=" + root, "METADATA_CACHE_PATH=" + filepath.Join(root, "metadata"),
		"HLS_CACHE_PATH=" + filepath.Join(root, "hls"), "BRANDING_PATH=" + filepath.Join(root, "branding"),
		"PLUGINS_PATH=" + filepath.Join(root, "plugins"), "TRANSCODE_HW_PROBE=off",
	}
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1\n%s", err, output)
	}
	if !strings.Contains(string(output), "address already in use") {
		t.Fatalf("process failed before reaching the listener\n%s", output)
	}
	if info, err := os.Stat(dbPath); err != nil || info.Size() == 0 {
		t.Fatalf("database was not persisted: %v", err)
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() != 0 {
		t.Errorf("shutdown left %d uncheckpointed WAL bytes", info.Size())
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
