// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package remotemedia plays files that another server holds, each standing in the data folder as a small pointer file
package remotemedia

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/mediapath"
)

// URL is relative to the address of the source and File to its folder. The token of the source is never part of it
type Pointer struct {
	Source string `json:"source"`
	URL    string `json:"url"`
	File   string `json:"file,omitempty"`
	Size   int64  `json:"size"`
}

// Folder is set when the files of the other server also lie on this one, and they are then read from there
type Source struct {
	BaseURL string
	Folder  string
	Headers map[string]string
	Client  *http.Client
}

const pointerMax = 16 << 10

// Fixed by Configure before the first request, so only the sources change while the server runs
var (
	root    string
	mu      sync.RWMutex
	sources = map[string]Source{}
)

var (
	errNotPointer = errors.New("not a pointer file")
	ErrNoSource   = errors.New("the plugin this file belongs to is not running")
)

// Pointers count only below dir, so nobody can plant one in a media folder
func Configure(dir string) {
	root = filepath.Clean(dir)
}

func Root() string {
	return root
}

func Holds(path string) bool {
	return root != "" && mediapath.Within(root, path)
}

// Sources live in memory only and end with the plugin that registered them
func Register(name string, source Source) {
	mu.Lock()
	defer mu.Unlock()
	sources[name] = source
}

func Unregister(name string) {
	mu.Lock()
	defer mu.Unlock()
	delete(sources, name)
}

func SourceNamed(name string) (Source, bool) {
	mu.RLock()
	defer mu.RUnlock()
	source, ok := sources[name]
	return source, ok
}

// The address of ref on the source. References that would leave its host are refused, since every request carries its token
func (s Source) Resolve(ref string) (string, error) {
	base, err := url.Parse(s.BaseURL)
	if err != nil || base.Host == "" {
		return "", errors.New("invalid address")
	}
	parsed, err := url.Parse(strings.TrimSpace(ref))
	if err != nil || ref == "" {
		return "", errors.New("invalid reference")
	}
	if parsed.Scheme == "" && parsed.Host == "" {
		joined := strings.TrimRight(base.EscapedPath(), "/") + "/" + strings.TrimLeft(parsed.EscapedPath(), "/")
		if parsed, err = url.Parse(base.Scheme + "://" + base.Host + joined + query(parsed)); err != nil {
			return "", errors.New("invalid reference")
		}
	}
	if !strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host) {
		return "", errors.New("the reference points to another server")
	}
	return parsed.String(), nil
}

func query(u *url.URL) string {
	if u.RawQuery == "" {
		return ""
	}
	return "?" + u.RawQuery
}

// Empty when the stated file is not in the folder of the source. A smaller one is still being written, a larger one got tags the source did not count
func (s Source) localFile(pointer Pointer) string {
	if s.Folder == "" || pointer.File == "" {
		return ""
	}
	full := filepath.Join(s.Folder, filepath.FromSlash(pointer.File))
	if !mediapath.Within(s.Folder, full) {
		return ""
	}
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() || info.Size() < pointer.Size {
		return ""
	}
	return full
}

// The modification time carries the version of the remote file. False means the pointer already said the same
func Write(path string, pointer Pointer, version time.Time) (bool, error) {
	if !Holds(path) {
		return false, errors.New("pointer outside of the remote folder")
	}
	version = version.Truncate(time.Second)
	if info, err := os.Stat(path); err == nil && info.ModTime().Equal(version) {
		if known, err := read(path); err == nil && known == pointer {
			return false, nil
		}
	}
	raw, err := json.Marshal(pointer)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := atomicfile.WriteFile(path, raw, 0o644); err != nil {
		return false, err
	}
	return true, os.Chtimes(path, version, version)
}

// Every pointer of a library lies in the folder named after its id
func RemoveLibrary(id string) error {
	folder := filepath.Join(root, id)
	if root == "" || filepath.Dir(folder) != root {
		return errors.New("not a library folder")
	}
	return os.RemoveAll(folder)
}

func read(path string) (Pointer, error) {
	var pointer Pointer
	if !Holds(path) {
		return pointer, errNotPointer
	}
	file, err := os.Open(path)
	if err != nil {
		return pointer, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, pointerMax))
	if err != nil {
		return pointer, err
	}
	if json.Unmarshal(raw, &pointer) != nil || pointer.Source == "" {
		return Pointer{}, errNotPointer
	}
	return pointer, nil
}

// What the source states for a file that is not on this machine
func Size(path string) (int64, error) {
	if pointer, err := read(path); err == nil {
		source, _ := SourceNamed(pointer.Source)
		if path = source.localFile(pointer); path == "" {
			return pointer.Size, nil
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// True only for files that come over the network, which are too slow to read whole for an answer somebody waits for
func Streamed(path string) bool {
	pointer, err := read(path)
	if err != nil {
		return false
	}
	source, ok := SourceNamed(pointer.Source)
	return !ok || source.localFile(pointer) == ""
}
