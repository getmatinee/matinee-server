// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package discovery announces the server on the local network with DNS-SD over multicast DNS, so the apps find it without an address
package discovery

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/brutella/dnssd"
	dnssdlog "github.com/brutella/dnssd/log"
)

// The apps browse for this type, and the clients are written against it, so it never changes
const ServiceType = "_matinee._tcp"

// Path is the base path in front of /api. URL is the public address and may be empty
type Announcement struct {
	Name    string
	Port    int
	Version string
	Scheme  string
	Path    string
	URL     string
}

// The TXT record holds only what a client needs to connect, never an account or a library
func (a Announcement) Text() map[string]string {
	return map[string]string{
		"txtvers": "1",
		"name":    a.Name,
		"version": a.Version,
		"scheme":  a.Scheme,
		"path":    a.Path,
		"url":     a.URL,
	}
}

// The short host name, since "Matinee on nas" reads better than the fully qualified one
func HostName() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	host, _, _ = strings.Cut(host, ".")
	return strings.TrimSpace(host)
}

type responderFactory func() (dnssd.Responder, error)

type Announcer struct {
	mu        sync.Mutex
	current   *Announcement
	cancel    context.CancelFunc
	done      chan struct{}
	logf      func(format string, args ...any)
	responder responderFactory
}

func NewAnnouncer(logf func(format string, args ...any)) *Announcer {
	// The library prints its own lines to stdout, and the announcer already logs what an admin needs
	dnssdlog.Info.Disable()
	return &Announcer{logf: logf, responder: dnssd.NewResponder}
}

// The goodbye packets go out on the old announcement's own sockets before a new one starts
const stopTimeout = 2 * time.Second

// Starts, restarts or stops the announcement so it matches want, where nil means off. A network without multicast only costs a log line
func (a *Announcer) Apply(want *Announcement) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if want != nil && a.current != nil && *want == *a.current {
		return
	}
	a.stopLocked()
	if want == nil {
		return
	}
	responder, err := a.responder()
	if err != nil {
		a.logf("Local network discovery is unavailable, the apps need the server address: %v", err)
		return
	}
	service, err := dnssd.NewService(dnssd.Config{Name: want.Name, Type: ServiceType, Port: want.Port, Text: want.Text()})
	if err != nil {
		a.logf("Local network discovery could not describe the server: %v", err)
		return
	}
	if _, err := responder.Add(service); err != nil {
		a.logf("Local network discovery could not announce the server: %v", err)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	announced := *want
	a.current, a.cancel, a.done = &announced, cancel, done
	go func() {
		defer close(done)
		if err := responder.Respond(ctx); err != nil && !errors.Is(err, context.Canceled) {
			a.logf("Local network discovery stopped: %v", err)
		}
	}()
	a.logf("Announcing %q as %s on port %d", want.Name, ServiceType, want.Port)
}

// Sends the goodbye and waits for it, at most until ctx ends
func (a *Announcer) Stop(ctx context.Context) {
	a.mu.Lock()
	cancel, done := a.cancel, a.done
	a.current, a.cancel, a.done = nil, nil, nil
	a.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (a *Announcer) stopLocked() {
	if a.cancel == nil {
		return
	}
	a.cancel()
	select {
	case <-a.done:
	case <-time.After(stopTimeout):
	}
	a.current, a.cancel, a.done = nil, nil, nil
}
