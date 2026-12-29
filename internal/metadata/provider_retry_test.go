// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the second try a provider request gets after a timeout or a lost connection, and an image download after a server error

package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The first request stalls past the client timeout, the second answers at once
func stallingImageServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + "0000000000000000"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func withShortProviderTimeout(t *testing.T, srv *httptest.Server) {
	t.Helper()
	previous := providerHTTPClient
	client := srv.Client()
	client.Timeout = 200 * time.Millisecond
	providerHTTPClient = client
	t.Cleanup(func() { providerHTTPClient = previous })
}

// Pooled connections that died behind a NAT stall every request, so a timeout has to end in a fresh dial
func TestATimedOutImageDownloadIsTriedOnceMoreOnAFreshConnection(t *testing.T) {
	srv, hits := stallingImageServer(t)
	withShortProviderTimeout(t, srv)

	path, err := DownloadImage(context.Background(), srv.URL+"/poster.jpg", filepath.Join(t.TempDir(), "poster.jpg"), 1<<20)
	if err != nil {
		t.Fatalf("the download failed after the retry: %v", err)
	}
	if filepath.Ext(path) != ".png" || hits.Load() != 2 {
		t.Errorf("stored %s after %d requests, want a png after two", path, hits.Load())
	}
}

func TestATimedOutProviderGetIsTriedOnceMore(t *testing.T) {
	srv, hits := stallingImageServer(t)
	withShortProviderTimeout(t, srv)

	data, err := httpGet(context.Background(), providerHTTPClient, srv.URL+"/answer", nil)
	if err != nil || len(data) == 0 || hits.Load() != 2 {
		t.Errorf("got %d bytes after %d requests with error %v, want an answer after two", len(data), hits.Load(), err)
	}
}

func TestACancelledDownloadIsNotRetried(t *testing.T) {
	srv, hits := stallingImageServer(t)
	withShortProviderTimeout(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if _, err := DownloadImage(ctx, srv.URL+"/poster.jpg", filepath.Join(t.TempDir(), "poster.jpg"), 1<<20); err == nil {
		t.Fatal("a cancelled download reported success")
	}
	if hits.Load() != 1 {
		t.Errorf("a cancelled download went out %d times", hits.Load())
	}
}

// The first request loses its connection, before the answer or halfway through the body, and the second one answers
func droppingImageServer(t *testing.T, midBody bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			if midBody {
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: 1000\r\n\r\n\x89PNG\r\n\x1a\n0000")
				_ = buf.Flush()
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + "0000000000000000"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// The health check closes a dead connection with requests still on it, and those must not become missing artwork
func TestADownloadThatLosesItsConnectionIsTriedOnceMore(t *testing.T) {
	for _, midBody := range []bool{false, true} {
		name := "before the answer"
		if midBody {
			name = "halfway through the body"
		}
		t.Run(name, func(t *testing.T) {
			srv, hits := droppingImageServer(t, midBody)
			withShortProviderTimeout(t, srv)

			path, err := DownloadImage(context.Background(), srv.URL+"/poster.jpg", filepath.Join(t.TempDir(), "poster.jpg"), 1<<20)
			if err != nil || filepath.Ext(path) != ".png" || hits.Load() != 2 {
				t.Errorf("stored %q after %d requests with error %v, want a png after two", path, hits.Load(), err)
			}
		})
	}
}

func TestAProviderGetThatLosesItsConnectionIsTriedOnceMore(t *testing.T) {
	srv, hits := droppingImageServer(t, true)
	withShortProviderTimeout(t, srv)

	data, err := httpGet(context.Background(), providerHTTPClient, srv.URL+"/answer", nil)
	if err != nil || len(data) == 0 || hits.Load() != 2 {
		t.Errorf("got %d bytes after %d requests with error %v, want an answer after two", len(data), hits.Load(), err)
	}
}

func TestADownloadThatCannotBeStoredIsNotRetried(t *testing.T) {
	srv, hits := droppingImageServer(t, false)
	hits.Store(1)
	withShortProviderTimeout(t, srv)
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := DownloadImage(context.Background(), srv.URL+"/poster.jpg", filepath.Join(blocker, "poster.jpg"), 1<<20); err == nil {
		t.Fatal("a download into a file path reported success")
	}
	if hits.Load() != 2 {
		t.Errorf("the provider was asked %d times, want once", hits.Load()-1)
	}
}

// Answers status to the first failures requests and a PNG after that
func failingImageServer(t *testing.T, status int, failures int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= failures {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + "0000000000000000"))
	}))
	t.Cleanup(srv.Close)
	previous := providerHTTPClient
	providerHTTPClient = srv.Client()
	pause := imageRetryPause
	imageRetryPause = time.Millisecond
	t.Cleanup(func() {
		providerHTTPClient = previous
		imageRetryPause = pause
	})
	return srv, &hits
}

func TestAnImageDownloadCutOffByAServerErrorIsTriedOnceMore(t *testing.T) {
	srv, hits := failingImageServer(t, http.StatusInternalServerError, 1)
	path, err := DownloadImage(context.Background(), srv.URL+"/front-500.jpg", filepath.Join(t.TempDir(), "cover.jpg"), 1<<20)
	if err != nil || filepath.Ext(path) != ".png" || hits.Load() != 2 {
		t.Errorf("download = %s, %v after %d requests, want a png after two", path, err, hits.Load())
	}
}

func TestAMissingImageIsNotAskedForTwice(t *testing.T) {
	srv, hits := failingImageServer(t, http.StatusNotFound, 10)
	_, err := DownloadImage(context.Background(), srv.URL+"/front-500.jpg", filepath.Join(t.TempDir(), "cover.jpg"), 1<<20)
	if err == nil || hits.Load() != 1 {
		t.Fatalf("download error %v after %d requests, want one failed request", err, hits.Load())
	}
	var status *httpStatusError
	if !errors.As(err, &status) || status.Status != http.StatusNotFound || !strings.Contains(err.Error(), strings.TrimPrefix(srv.URL, "http://")) {
		t.Errorf("error %q, want the 404 with the host that answered", err)
	}
}
