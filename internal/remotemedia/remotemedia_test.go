// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a pointer reads like the file it stands for, whatever the connection does, and never carries the token anywhere else

package remotemedia

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Serves content at /media/a.mp4 for the right token. cutAfter breaks every answer after that many bytes, and fail answers that many requests with 503 first
type videoServer struct {
	*httptest.Server
	content  []byte
	cutAfter int
	stall    bool
	fail     atomic.Int32
	requests atomic.Int32
}

type cuttingWriter struct {
	http.ResponseWriter
	left  int
	stall <-chan struct{}
}

func (w *cuttingWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		_, _ = w.ResponseWriter.Write(p[:w.left])
		if w.stall != nil {
			w.ResponseWriter.(http.Flusher).Flush()
			<-w.stall
		}
		panic(http.ErrAbortHandler)
	}
	w.left -= len(p)
	return w.ResponseWriter.Write(p)
}

func newVideoServer(t *testing.T, size int) *videoServer {
	t.Helper()
	server := &videoServer{content: make([]byte, size)}
	random := rand.NewChaCha8([32]byte{1})
	_, _ = random.Read(server.content)
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.requests.Add(1)
		switch {
		case r.Header.Get("Authorization") != "Token right":
			w.WriteHeader(http.StatusForbidden)
		case server.fail.Add(-1) >= 0:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/media/moved.mp4":
			http.Redirect(w, r, "http://localhost.invalid/a.mp4", http.StatusFound)
		case r.URL.Path != "/media/a.mp4":
			http.NotFound(w, r)
		default:
			if server.cutAfter > 0 {
				cutting := &cuttingWriter{ResponseWriter: w, left: server.cutAfter}
				if server.stall {
					cutting.stall = r.Context().Done()
				}
				w = cutting
			}
			http.ServeContent(w, r, "a.mp4", time.Time{}, bytes.NewReader(server.content))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// Registers the server under the name tube and writes one pointer to ref
func pointTo(t *testing.T, server *videoServer, ref, token string) string {
	t.Helper()
	Configure(t.TempDir())
	Register("tube", Source{BaseURL: server.URL, Headers: map[string]string{"Authorization": "Token " + token}, Client: &http.Client{CheckRedirect: SameHostOnly}})
	pauses := retryPauses
	retryPauses = []time.Duration{0, time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		retryPauses = pauses
		Unregister("tube")
		Configure("")
	})
	path := filepath.Join(Root(), "library", "channel", "a.mp4")
	if _, err := Write(path, Pointer{Source: "tube", URL: ref, File: "channel/a.mp4", Size: int64(len(server.content))}, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	return path
}

func readAll(t *testing.T, path string) ([]byte, error) {
	t.Helper()
	file, err := Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func TestAFileArrivesWholeOverABreakingConnection(t *testing.T) {
	server := newVideoServer(t, 1<<20)
	server.cutAfter = 100_000
	server.fail.Store(2)
	path := pointTo(t, server, "/media/a.mp4", "right")
	got, err := readAll(t, path)
	if err != nil || !bytes.Equal(got, server.content) {
		t.Errorf("read %d of %d bytes, err %v", len(got), len(server.content), err)
	}
	if requests := server.requests.Load(); requests < 10 {
		t.Errorf("%d requests, so the connection never broke", requests)
	}
}

func TestAStalledConnectionIsReplaced(t *testing.T) {
	server := newVideoServer(t, 300_000)
	server.cutAfter, server.stall = 100_000, true
	path := pointTo(t, server, "/media/a.mp4", "right")
	idle := idleTimeout
	idleTimeout = 50 * time.Millisecond
	defer func() { idleTimeout = idle }()
	if got, err := readAll(t, path); err != nil || !bytes.Equal(got, server.content) {
		t.Errorf("read %d of %d bytes, err %v", len(got), len(server.content), err)
	}
}

func TestSeekingReadsFromTheNewPlace(t *testing.T) {
	server := newVideoServer(t, 1<<20)
	file, err := Open(context.Background(), pointTo(t, server, "/media/a.mp4", "right"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, offset := range []int64{0, 4096, 5000, 900_000, 10, 1<<20 - 3} {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		want := server.content[offset:min(offset+1000, 1<<20)]
		got := make([]byte, len(want))
		if _, err := io.ReadFull(file, got); err != nil || !bytes.Equal(got, want) {
			t.Errorf("at %d read the wrong bytes, err %v", offset, err)
		}
	}
	if size, err := file.Seek(0, io.SeekEnd); err != nil || size != 1<<20 {
		t.Errorf("the end is at %d, err %v", size, err)
	}
}

func TestLastingFailuresAreNotRepeated(t *testing.T) {
	for _, tc := range []struct {
		name, ref, token string
		want             func(error) bool
	}{
		{"a refused token", "/media/a.mp4", "wrong", func(err error) bool { return strings.Contains(err.Error(), "403") }},
		{"a deleted video", "/media/gone.mp4", "right", func(err error) bool { return errors.Is(err, fs.ErrNotExist) }},
		{"a redirect to another host", "/media/moved.mp4", "right", func(err error) bool { return strings.Contains(err.Error(), "another server") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newVideoServer(t, 5000)
			_, err := readAll(t, pointTo(t, server, tc.ref, tc.token))
			if err == nil || !tc.want(err) {
				t.Fatalf("err = %v", err)
			}
			if requests := server.requests.Load(); requests > 1 && tc.name != "a redirect to another host" {
				t.Errorf("asked %d times", requests)
			}
		})
	}
}

// TubeArchivist counts the bytes before it writes the cover and the tags into the file
func TestAVideoLargerThanItsSourceSaysIsReadWhole(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	if _, err := Write(path, Pointer{Source: "tube", URL: "/media/a.mp4", File: "channel/a.mp4", Size: 4000}, time.Unix(1700000001, 0)); err != nil {
		t.Fatal(err)
	}
	if got, err := readAll(t, path); err != nil || !bytes.Equal(got, server.content) {
		t.Errorf("read %d of %d bytes from the other server, err %v", len(got), len(server.content), err)
	}

	asked := server.requests.Load()
	source, _ := SourceNamed("tube")
	source.Folder = t.TempDir()
	Register("tube", source)
	local := filepath.Join(source.Folder, "channel", "a.mp4")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, server.content, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readAll(t, path); err != nil || !bytes.Equal(got, server.content) || server.requests.Load() != asked || Streamed(path) {
		t.Errorf("read %d bytes with %d more requests, err %v", len(got), server.requests.Load()-asked, err)
	}
	if size, err := Size(path); err != nil || size != 5000 {
		t.Errorf("size %d, err %v", size, err)
	}
}

func TestAVideoReplacedWhileItPlaysIsRefusedOnce(t *testing.T) {
	server := newVideoServer(t, 1<<20)
	path := pointTo(t, server, "/media/a.mp4", "right")
	file, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	server.content = server.content[:900_000]
	if _, err := io.ReadAll(file); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("the player got bytes of another file, err %v", err)
	}
	if got, err := readAll(t, path); err != nil || !bytes.Equal(got, server.content) {
		t.Errorf("the next start read %d of %d bytes, err %v", len(got), len(server.content), err)
	}
}

func TestCheckTellsAMissingVideoFromAnUnreachableServer(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	for range 3 {
		if err := Check(context.Background(), path); err != nil {
			t.Fatalf("an existing video failed: %v", err)
		}
	}
	if requests := server.requests.Load(); requests != 1 {
		t.Errorf("three checks within a minute asked %d times", requests)
	}
	gone := pointTo(t, server, "/media/gone.mp4", "right")
	if err := Check(context.Background(), gone); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a deleted video answered %v", err)
	}
	server.Close()
	if err := Check(context.Background(), gone); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an unreachable server answered %v, which would remove the title", err)
	}
	Unregister("tube")
	if err := Check(context.Background(), gone); !errors.Is(err, ErrNoSource) {
		t.Errorf("a stopped plugin answered %v", err)
	}
}

func TestReferencesStayOnTheServerOfTheSource(t *testing.T) {
	source := Source{BaseURL: "https://tube.example/ta/"}
	for ref, want := range map[string]string{
		"/media/a b.mp4":                       "https://tube.example/ta/media/a%20b.mp4",
		"media/a%2Fb.mp4?x=1":                  "https://tube.example/ta/media/a%2Fb.mp4?x=1",
		"https://tube.example/media/a.mp4":     "https://tube.example/media/a.mp4",
		"https://elsewhere.example/a.mp4":      "",
		"//elsewhere.example/a.mp4":            "",
		"http://tube.example/a.mp4":            "",
		"https://tube.example@elsewhere/a.mp4": "",
		"":                                     "",
	} {
		got, err := source.Resolve(ref)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q resolved to %q (%v), want %q", ref, got, err, want)
		}
	}
}

func TestPointersCountOnlyInTheRemoteFolder(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	planted := filepath.Join(t.TempDir(), "planted.mp4")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planted, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readAll(t, planted); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("a pointer in a media folder was followed, err %v", err)
	}
	if args := FFmpegArgs([]string{"-i", planted}); args[1] != planted {
		t.Errorf("ffmpeg would open %s", args[1])
	}
	if strings.Contains(string(raw), "right") {
		t.Error("the pointer holds the token")
	}
}

func TestFilesInTheFolderOfTheSourceAreReadFromThere(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	source, _ := SourceNamed("tube")
	source.Folder = t.TempDir()
	Register("tube", source)
	if !Streamed(path) {
		t.Error("a file that is not in the folder counts as local")
	}
	local := filepath.Join(source.Folder, "channel", "a.mp4")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, server.content, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readAll(t, path)
	if err != nil || !bytes.Equal(got, server.content) || server.requests.Load() != 0 {
		t.Errorf("read %d bytes with %d requests, err %v", len(got), server.requests.Load(), err)
	}
	if args := FFmpegArgs([]string{"-i", path}); args[1] != local || Streamed(path) {
		t.Errorf("ffmpeg would open %s", args[1])
	}
	if err := os.WriteFile(local, server.content[:100], 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readAll(t, path); err != nil || !bytes.Equal(got, server.content) {
		t.Errorf("a half-written local file was used, err %v", err)
	}
	for _, escape := range []string{"../../etc/passwd", "../" + filepath.Base(source.Folder) + "x/a.mp4"} {
		if local := source.localFile(Pointer{File: escape}); local != "" {
			t.Errorf("%s left the folder", escape)
		}
	}
}

func TestFFmpegReadsThroughTheRelayWithoutTheToken(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	args := []string{"-i", path, "-f", "null", "-"}
	given := FFmpegArgs(args)
	if args[1] != path || len(given) != len(args) || !strings.HasPrefix(given[1], "http://127.0.0.1:") || !strings.HasSuffix(given[1], ".mp4") {
		t.Fatalf("arguments %v became %v", args, given)
	}
	get := func(address string) (int, []byte) {
		req, _ := http.NewRequest(http.MethodGet, address, nil)
		req.Header.Set("Range", "bytes=1000-1999")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	if status, body := get(given[1]); status != http.StatusPartialContent || !bytes.Equal(body, server.content[1000:2000]) {
		t.Errorf("the relay answered %d with %d bytes", status, len(body))
	}
	parts := strings.SplitN(given[1], "/", 5)
	if status, _ := get(strings.Join([]string{parts[0], parts[1], parts[2], "guessed", parts[4]}, "/")); status != http.StatusNotFound {
		t.Errorf("a wrong secret answered %d", status)
	}
	if text := Redact("Error opening " + given[1]); strings.Contains(text, parts[3]) {
		t.Errorf("the secret stays in %s", text)
	}
}

func TestAnUnchangedPointerIsNotWrittenAgain(t *testing.T) {
	server := newVideoServer(t, 5000)
	path := pointTo(t, server, "/media/a.mp4", "right")
	pointer := Pointer{Source: "tube", URL: "/media/a.mp4", File: "channel/a.mp4", Size: 5000}
	if changed, err := Write(path, pointer, time.Unix(1700000000, 500)); err != nil || changed {
		t.Errorf("the same video wrote its pointer again, err %v", err)
	}
	if changed, err := Write(path, pointer, time.Unix(1700000900, 0)); err != nil || !changed {
		t.Errorf("a new version kept the old pointer, err %v", err)
	}
	if size, err := Size(path); err != nil || size != 5000 {
		t.Errorf("size %d, err %v", size, err)
	}
	if _, err := Write(filepath.Join(t.TempDir(), "x.mp4"), pointer, time.Now()); err == nil {
		t.Error("a pointer was written outside of the remote folder")
	}
}
