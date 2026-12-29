// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Hands remote files to ffmpeg from an address inside this server, since the shipped ffmpeg speaks no TLS and must not see the token

package remotemedia

import (
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/randtoken"
)

// The base ends in a random secret, so other programs on this machine cannot ask the relay for files
var relayBase = sync.OnceValue(func() string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		logbuffer.Logf("error", "stream", "Could not start the relay for remote files: %v", err)
		return ""
	}
	// Only ffmpeg reads the lower case name first, and it would send even loopback requests through a proxy
	_ = os.Setenv("no_proxy", strings.TrimPrefix(os.Getenv("no_proxy")+",127.0.0.1", ","))
	prefix := "/" + randtoken.New("") + "/"
	go func() { _ = http.Serve(listener, http.StripPrefix(prefix, http.HandlerFunc(serveRelay))) }()
	return "http://" + listener.Addr().String() + prefix
})

func serveRelay(w http.ResponseWriter, r *http.Request) {
	encoded, _, _ := strings.Cut(r.URL.Path, "/")
	path, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || !Holds(string(path)) {
		http.NotFound(w, r)
		return
	}
	file, err := Open(r.Context(), string(path))
	if err != nil {
		logbuffer.Logf("warn", "stream", "Could not open %s: %v", path, err)
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", contentType(string(path)))
	http.ServeContent(w, r, "", file.Modified, file)
}

// What ffmpeg opens instead of path. Files that are no pointers keep their path
func ffmpegInput(path string) string {
	pointer, err := read(path)
	if err != nil {
		return path
	}
	if source, ok := SourceNamed(pointer.Source); ok {
		if local := source.localFile(pointer); local != "" {
			return local
		}
	}
	base := relayBase()
	if base == "" {
		return path
	}
	return base + base64.RawURLEncoding.EncodeToString([]byte(path)) + "/video" + strings.ToLower(filepath.Ext(path))
}

// Arguments that are the path of a pointer become something ffmpeg can open
func FFmpegArgs(args []string) []string {
	if root == "" {
		return args
	}
	var out []string
	for n, arg := range args {
		if !Holds(arg) {
			continue
		}
		if out == nil {
			out = append([]string(nil), args...)
		}
		out[n] = ffmpegInput(arg)
	}
	if out == nil {
		return args
	}
	return out
}

// Text without the secret of the relay, which ffmpeg repeats in its error messages
func Redact(text string) string {
	if root == "" || !strings.Contains(text, "http://127.0.0.1:") {
		return text
	}
	return strings.ReplaceAll(text, relayBase(), "remote:")
}
