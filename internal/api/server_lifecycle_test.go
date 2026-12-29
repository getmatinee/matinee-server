// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests worker cancellation on listener failure and normal server shutdown

package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
)

func TestServerStartAlwaysStopsBackgroundWork(t *testing.T) {
	for _, failed := range []bool{true, false} {
		name := "cancelled"
		if failed {
			name = "listener_failure"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root)
			s := NewServer(&config.Config{
				JWTSecret: "lifecycle-test-secret", MediaPath: root,
				MetadataCachePath: filepath.Join(root, "metadata"),
				HLSCachePath:      filepath.Join(root, "hls"),
				BrandingPath:      filepath.Join(root, "branding"),
				PluginsPath:       filepath.Join(root, "plugins"),
			}, dbtest.Open(t))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			addr := "127.0.0.1:invalid-port"
			if !failed {
				addr = "127.0.0.1:0"
				cancel()
			}
			err := s.Start(ctx, addr)
			if (err != nil) != failed {
				t.Errorf("Start error = %v, want failure %t", err, failed)
			}
			if s.background.Err() == nil {
				t.Error("server returned with background work still enabled")
			}
			if err := s.plugins.Load("after-shutdown"); !errors.Is(err, context.Canceled) {
				t.Errorf("plugin manager accepts work after server shutdown: %v", err)
			}
			if watches := s.jobs.WatchStatus(); watches != nil {
				t.Errorf("change detection still runs after shutdown: %v", watches)
			}
		})
	}
}

func TestHTTPDrainTimeoutDoesNotExhaustPluginShutdown(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	s := NewServer(&config.Config{
		JWTSecret: "lifecycle-test-secret", MediaPath: root,
		MetadataCachePath: filepath.Join(root, "metadata"),
		HLSCachePath:      filepath.Join(root, "hls"),
		BrandingPath:      filepath.Join(root, "branding"),
		PluginsPath:       filepath.Join(root, "plugins"),
	}, dbtest.Open(t))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	entered, exited := make(chan struct{}), make(chan struct{})
	s.router.GET("/blocked-download", func(c *gin.Context) {
		close(entered)
		<-c.Request.Context().Done()
		close(exited)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var startErr error
	go func() { startErr = s.Start(ctx, addr); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	client := &http.Client{Timeout: 10 * time.Second}
	go func() {
		for range 100 {
			resp, err := client.Get("http://" + addr + "/blocked-download")
			if err == nil {
				_ = resp.Body.Close()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP handler never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("shutdown exceeded its drain and cleanup budgets")
	}
	if startErr != nil {
		t.Fatalf("normal cancellation reported a crash: %v", startErr)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out HTTP connection remained open")
	}
}

func TestShutdownFlushesHistoryBeforeWaitingForBackgroundWork(t *testing.T) {
	f := newPlaybackFixture(t, "movie")
	root := t.TempDir()
	t.Setenv("PATH", root)
	f.server = NewServer(&config.Config{
		JWTSecret: "lifecycle-test-secret", MediaPath: root,
		MetadataCachePath: filepath.Join(root, "metadata"),
		HLSCachePath:      filepath.Join(root, "hls"),
		BrandingPath:      filepath.Join(root, "branding"),
		PluginsPath:       filepath.Join(root, "plugins"),
	}, f.db)
	if !f.server.backgroundWork.Enter() {
		t.Fatal("background gate was already closed")
	}
	at := time.Now().Add(-time.Minute)
	f.server.recordPlayEvent(f.userID, f.fileID, "movie", 110, false, at)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- f.server.Start(ctx, "127.0.0.1:0") }()
	t.Cleanup(func() {
		f.server.backgroundWork.Leave()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if row := f.history(t); row.sessions == 1 && row.position == 110 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("history remained buffered while shutdown waited for unrelated work")
}
