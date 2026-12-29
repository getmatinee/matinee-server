// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for what the announcement carries and how the setting starts, changes and stops it

package discovery

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/brutella/dnssd"
)

type fakeResponder struct {
	mu       sync.Mutex
	services []dnssd.Service
	running  int
	stopped  int
}

func (f *fakeResponder) Add(srv dnssd.Service) (dnssd.ServiceHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.services = append(f.services, srv)
	return nil, nil
}

func (f *fakeResponder) Remove(dnssd.ServiceHandle) {}

func (f *fakeResponder) Respond(ctx context.Context) error {
	f.mu.Lock()
	f.running++
	f.mu.Unlock()
	<-ctx.Done()
	f.mu.Lock()
	f.running--
	f.stopped++
	f.mu.Unlock()
	return ctx.Err()
}

func (f *fakeResponder) Debug(context.Context, dnssd.ReadFunc) {}

func (f *fakeResponder) snapshot() (int, int, []dnssd.Service) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, f.stopped, slices.Clone(f.services)
}

func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTheRecordCarriesWhatAClientNeedsAndNothingElse(t *testing.T) {
	text := Announcement{Name: "nas", Port: 8080, Version: "2.3.0", Scheme: "http", URL: "https://media.example.com"}.Text()
	keys := make([]string, 0, len(text))
	for key := range text {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if want := []string{"name", "path", "scheme", "txtvers", "url", "version"}; !slices.Equal(keys, want) {
		t.Errorf("TXT keys = %v, want %v", keys, want)
	}
	if text["name"] != "nas" || text["version"] != "2.3.0" || text["scheme"] != "http" || text["path"] != "" || text["url"] != "https://media.example.com" {
		t.Errorf("TXT = %v", text)
	}
}

func TestTheSettingStartsChangesAndStopsTheAnnouncement(t *testing.T) {
	var made []*fakeResponder
	a := &Announcer{logf: func(string, ...any) {}, responder: func() (dnssd.Responder, error) {
		f := &fakeResponder{}
		made = append(made, f)
		return f, nil
	}}
	first := Announcement{Name: "nas", Port: 8080, Version: "2.3.0", Scheme: "http"}
	a.Apply(&first)
	waitFor(t, func() bool { running, _, _ := made[0].snapshot(); return running == 1 })
	if _, _, services := made[0].snapshot(); len(services) != 1 || services[0].Type != ServiceType || services[0].Port != 8080 || services[0].Name != "nas" {
		t.Fatalf("announced %+v", services)
	}

	a.Apply(&first)
	if len(made) != 1 {
		t.Errorf("an unchanged setting started %d responders, want the one that runs", len(made))
	}

	renamed := first
	renamed.Name = "living room"
	a.Apply(&renamed)
	if len(made) != 2 {
		t.Fatalf("a new name started %d responders, want a second one", len(made))
	}
	if running, stopped, _ := made[0].snapshot(); running != 0 || stopped != 1 {
		t.Errorf("the old announcement is still running (%d) after a rename", running)
	}

	a.Apply(nil)
	if running, stopped, _ := made[1].snapshot(); running != 0 || stopped != 1 {
		t.Errorf("switching the setting off left the announcement running (%d)", running)
	}
}

// Containers on a bridge network have no multicast, and the server must start all the same
func TestAMissingMulticastNetworkOnlyLogs(t *testing.T) {
	var logged []string
	a := &Announcer{
		logf:      func(format string, _ ...any) { logged = append(logged, format) },
		responder: func() (dnssd.Responder, error) { return nil, errors.New("no multicast interface") },
	}
	a.Apply(&Announcement{Name: "nas", Port: 8080, Version: "2.3.0", Scheme: "http"})
	if len(logged) != 1 {
		t.Errorf("logged %v, want one warning", logged)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a.Stop(ctx)
}

func TestStopEndsTheAnnouncementWithinItsDeadline(t *testing.T) {
	f := &fakeResponder{}
	a := &Announcer{logf: func(string, ...any) {}, responder: func() (dnssd.Responder, error) { return f, nil }}
	a.Apply(&Announcement{Name: "nas", Port: 8080, Version: "2.3.0", Scheme: "http"})
	waitFor(t, func() bool { running, _, _ := f.snapshot(); return running == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a.Stop(ctx)
	if running, stopped, _ := f.snapshot(); running != 0 || stopped != 1 {
		t.Errorf("Stop left the responder running (%d)", running)
	}
}
