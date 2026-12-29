// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package logbuffer keeps a ring of recent log entries for the admin log viewer and carries the admin alert stream
package logbuffer

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const defaultCapacity = 2000

type Entry struct {
	Timestamp time.Time         `json:"timestamp"`
	Level     string            `json:"level"`
	Source    string            `json:"source"`
	Message   string            `json:"message"`
	Code      string            `json:"code,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
}

const alertHistoryCap = 200

var (
	mu             sync.RWMutex
	entries        []Entry
	capacity       = defaultCapacity
	listeners      []chan Entry
	alertListeners []chan Entry
	recentAlerts   []Entry
	stderrLog      = log.New(os.Stderr, "", log.LstdFlags)
)

func Append(level, source, message string) {
	store(Entry{Timestamp: time.Now().UTC(), Level: level, Source: source, Message: message})
}

func Log(level, source, message string) {
	Append(level, source, message)
	stderrLog.Print(message)
}

func Logf(level, source, format string, args ...any) {
	Log(level, source, fmt.Sprintf(format, args...))
}

func AlertCoded(level, source, message, code string, params map[string]string) {
	e := store(Entry{Timestamp: time.Now().UTC(), Level: level, Source: source, Message: message, Code: code, Params: params})
	stderrLog.Printf("[ALERT] %s", message)
	mu.Lock()
	if len(recentAlerts) >= alertHistoryCap {
		recentAlerts = recentAlerts[1:]
	}
	recentAlerts = append(recentAlerts, e)
	subs := append([]chan Entry(nil), alertListeners...)
	mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- e:
		default:
		}
	}
}

func RecentAlerts(within time.Duration) []Entry {
	cutoff := time.Now().Add(-within)
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Entry, 0, len(recentAlerts))
	for _, e := range recentAlerts {
		if e.Timestamp.After(cutoff) {
			out = append(out, e)
		}
	}
	return out
}

func store(e Entry) Entry {
	mu.Lock()
	if len(entries) >= capacity {
		entries = entries[1:]
	}
	entries = append(entries, e)
	subs := append([]chan Entry(nil), listeners...)
	mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- e:
		default:
		}
	}
	return e
}

func Snapshot(n int) []Entry {
	mu.RLock()
	defer mu.RUnlock()
	if n <= 0 || n > len(entries) {
		n = len(entries)
	}
	start := len(entries) - n
	out := make([]Entry, n)
	copy(out, entries[start:])
	return out
}

func Subscribe() chan Entry {
	ch := make(chan Entry, 64)
	mu.Lock()
	listeners = append(listeners, ch)
	mu.Unlock()
	return ch
}

func Unsubscribe(ch chan Entry) {
	mu.Lock()
	defer mu.Unlock()
	for i, l := range listeners {
		if l == ch {
			listeners = append(listeners[:i], listeners[i+1:]...)
			close(ch)
			return
		}
	}
}

func SubscribeAlerts() chan Entry {
	ch := make(chan Entry, 64)
	mu.Lock()
	alertListeners = append(alertListeners, ch)
	mu.Unlock()
	return ch
}

func UnsubscribeAlerts(ch chan Entry) {
	mu.Lock()
	defer mu.Unlock()
	for i, l := range alertListeners {
		if l == ch {
			alertListeners = append(alertListeners[:i], alertListeners[i+1:]...)
			close(ch)
			return
		}
	}
}

func InstallGlobalLogger() {
	log.SetOutput(io.MultiWriter(os.Stderr, NewTeeWriter()))
}

var stdlibTimestampRe = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(\.\d+)? `)

// Only a fallback for output Matinee does not control, since a title containing "failed" is not a failure
func classify(msg string) (string, string) {
	msg = stdlibTimestampRe.ReplaceAllString(msg, "")
	switch {
	case strings.HasPrefix(msg, "[DEBUG]"):
		return "debug", msg
	case strings.Contains(msg, "Warning") || strings.Contains(msg, "WARNING") || strings.Contains(msg, "warn"):
		return "warn", msg
	case strings.Contains(msg, "Error") || strings.Contains(msg, "error") ||
		strings.Contains(msg, "Failed") || strings.Contains(msg, "failed") ||
		strings.Contains(msg, "panic"):
		return "error", msg
	default:
		return "info", msg
	}
}

func NewTeeWriter() io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		msg := string(bytes.TrimSpace(p))
		if msg != "" {
			level, cleaned := classify(msg)
			Append(level, "backend", cleaned)
		}
		return len(p), nil
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
