// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Opens a pointer like the file it stands for, over HTTP ranges that pick up again where a connection broke

package remotemedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	checkTimeout = 10 * time.Second
	checkedFor   = time.Minute
	skipMax      = 128 << 10
)

// Shortened by tests
var (
	idleTimeout = 30 * time.Second
	retryPauses = []time.Duration{0, 250 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}
)

// Modified is the version of the file, whichever way it is read
type File struct {
	io.ReadSeekCloser
	Modified time.Time
}

// Files that are no pointers open from disk
func Open(ctx context.Context, path string) (*File, error) {
	pointer, err := read(path)
	if errors.Is(err, errNotPointer) {
		return openLocal(path)
	}
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	source, ok := SourceNamed(pointer.Source)
	if !ok {
		return nil, ErrNoSource
	}
	if local := source.localFile(pointer); local != "" {
		file, err := openLocal(local)
		if err != nil {
			return nil, err
		}
		file.Modified = info.ModTime()
		return file, nil
	}
	remote, err := newRemoteFile(ctx, source, pointer)
	if err != nil {
		return nil, err
	}
	for err := remote.learnSize(); err != nil; err = remote.learnSize() {
		if err := remote.waitToRetry(err); err != nil {
			return nil, err
		}
	}
	remote.failures = 0
	return &File{ReadSeekCloser: remote, Modified: info.ModTime()}, nil
}

func openLocal(path string) (*File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &File{ReadSeekCloser: file, Modified: info.ModTime()}, nil
}

type checkedSize struct {
	size int64
	at   time.Time
}

var checked sync.Map

// Asked at most once a minute per file, since the size a source states can be older than its file
func (f *remoteFile) learnSize() error {
	if last, ok := checked.Load(f.address); ok && time.Since(last.(checkedSize).at) < checkedFor {
		f.size = last.(checkedSize).size
		return nil
	}
	size, err := f.askSize()
	if err != nil {
		return err
	}
	checked.Range(func(key, known any) bool {
		if time.Since(known.(checkedSize).at) >= checkedFor {
			checked.Delete(key)
		}
		return true
	})
	checked.Store(f.address, checkedSize{size, time.Now()})
	f.size = size
	return nil
}

// Asks the other server for one byte, at most once a minute per file. A file missing there answers fs.ErrNotExist
func Check(ctx context.Context, path string) error {
	pointer, err := read(path)
	if err != nil {
		if !errors.Is(err, errNotPointer) {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		return file.Close()
	}
	source, ok := SourceNamed(pointer.Source)
	if !ok {
		return ErrNoSource
	}
	if source.localFile(pointer) != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	remote, err := newRemoteFile(ctx, source, pointer)
	if err != nil {
		return err
	}
	return remote.learnSize()
}

// Asked for once more only when the failure can pass by itself
type statusError int

func (e statusError) Error() string {
	return "the other server answered " + strconv.Itoa(int(e))
}

func (e statusError) Is(target error) bool {
	return target == fs.ErrNotExist && (e == http.StatusNotFound || e == http.StatusGone)
}

func (e statusError) permanent() bool {
	return e < http.StatusInternalServerError && e != http.StatusTooManyRequests && e != http.StatusRequestTimeout
}

// Used by one goroutine at a time. bodyAt is where the open response continues, which a seek leaves behind
type remoteFile struct {
	ctx      context.Context
	source   Source
	address  string
	size     int64
	offset   int64
	body     io.ReadCloser
	bodyAt   int64
	cancel   context.CancelFunc
	failures int
}

func newRemoteFile(ctx context.Context, source Source, pointer Pointer) (*remoteFile, error) {
	address, err := source.Resolve(pointer.URL)
	if err != nil {
		return nil, err
	}
	return &remoteFile{ctx: ctx, source: source, address: address}, nil
}

// Pictures and subtitles of the source, which are fetched whole
func (s Source) Get(ctx context.Context, ref string) (io.ReadCloser, error) {
	address, err := s.Resolve(ref)
	if err != nil {
		return nil, err
	}
	resp, err := s.request(ctx, address, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (s Source) request(ctx context.Context, address, byteRange string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	for name, value := range s.Headers {
		req.Header.Set(name, value)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, statusError(resp.StatusCode)
	}
	return resp, nil
}

func (f *remoteFile) askSize() (int64, error) {
	resp, err := f.source.request(f.ctx, f.address, "bytes=0-0")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return 0, errors.New("the other server does not support seeking")
	}
	_, total, err := contentRange(resp)
	return total, err
}

func contentRange(resp *http.Response) (start, total int64, err error) {
	var end int64
	header := resp.Header.Get("Content-Range")
	if _, err := fmt.Sscanf(header, "bytes %d-%d/%d", &start, &end, &total); err != nil {
		return 0, 0, fmt.Errorf("unusable range %q", header)
	}
	return start, total, nil
}

// Picks up at the current offset. Answers for another file size are refused, since the player was told the size of the old one
func (f *remoteFile) connect() error {
	ctx, cancel := context.WithCancel(f.ctx)
	resp, err := f.source.request(ctx, f.address, "bytes="+strconv.FormatInt(f.offset, 10)+"-")
	if err != nil {
		cancel()
		return err
	}
	start, total := int64(0), resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		start, total, err = contentRange(resp)
	}
	switch {
	case err != nil:
	case start != f.offset:
		err = errors.New("the other server does not support seeking")
	case total != f.size:
		checked.Delete(f.address)
		err = errors.New("the file changed on the other server while it was read")
	}
	if err != nil {
		cancel()
		_ = resp.Body.Close()
		return permanentError{err}
	}
	f.body, f.bodyAt, f.cancel = resp.Body, f.offset, cancel
	return nil
}

type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func canRetry(err error) bool {
	var status statusError
	var permanent permanentError
	return !errors.As(err, &permanent) && (!errors.As(err, &status) || !status.permanent())
}

func (f *remoteFile) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if f.offset >= f.size {
			return 0, io.EOF
		}
		n, err := f.readOnce(p)
		if n > 0 {
			f.failures = 0
			return n, nil
		}
		if err == nil {
			continue
		}
		f.drop()
		if err := f.waitToRetry(err); err != nil {
			return 0, err
		}
	}
}

// Answers nil once the next try is due
func (f *remoteFile) waitToRetry(err error) error {
	if ctxErr := f.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !canRetry(err) || f.failures >= len(retryPauses) {
		return err
	}
	pause := time.NewTimer(retryPauses[f.failures])
	f.failures++
	select {
	case <-pause.C:
		return nil
	case <-f.ctx.Done():
		pause.Stop()
		return f.ctx.Err()
	}
}

func (f *remoteFile) readOnce(p []byte) (int, error) {
	if f.body != nil && f.bodyAt != f.offset {
		ahead := f.offset - f.bodyAt
		if ahead < 0 || ahead > skipMax {
			f.drop()
		} else if err := f.skip(ahead); err != nil {
			return 0, err
		}
	}
	if f.body == nil {
		if err := f.connect(); err != nil {
			return 0, err
		}
	}
	if left := f.size - f.offset; int64(len(p)) > left {
		p = p[:left]
	}
	n, err := f.readBody(p)
	f.offset += int64(n)
	if err == io.EOF && f.offset < f.size {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// Connections that went quiet are cut, since the other end of a dead one never says so
func (f *remoteFile) readBody(p []byte) (int, error) {
	watchdog := time.AfterFunc(idleTimeout, f.cancel)
	n, err := f.body.Read(p)
	watchdog.Stop()
	f.bodyAt += int64(n)
	return n, err
}

func (f *remoteFile) skip(count int64) error {
	buffer := make([]byte, 32<<10)
	for count > 0 {
		n, err := f.readBody(buffer[:min(count, int64(len(buffer)))])
		count -= int64(n)
		if err != nil && count > 0 {
			return err
		}
	}
	return nil
}

func (f *remoteFile) drop() {
	if f.body == nil {
		return
	}
	f.cancel()
	_ = f.body.Close()
	f.body = nil
}

func (f *remoteFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		offset += f.size
	}
	if offset < 0 {
		return 0, errors.New("negative position")
	}
	f.offset = offset
	return offset, nil
}

func (f *remoteFile) Close() error {
	f.drop()
	return nil
}

// Refuses to follow a redirect to another host, since the headers of the request carry the token
func SameHostOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if first := via[0].URL; !strings.EqualFold(req.URL.Host, first.Host) || req.URL.Scheme != first.Scheme {
		return errors.New("redirected to another server")
	}
	return nil
}

func contentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	default:
		return "video/mp4"
	}
}
