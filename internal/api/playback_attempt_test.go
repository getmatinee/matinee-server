// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Reports from a replaced playback must not move the position of the one that replaced it

package api

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlaybackAttemptSupersedesTheEarlierOne(t *testing.T) {
	s := &Server{}
	user, file := uuid.NewString(), uuid.NewString()
	first := s.registerPlaybackAttempt(user, file)
	if first == "" {
		t.Fatal("registering an attempt returned no id")
	}
	if !s.attemptIsCurrent(user, file, first) {
		t.Fatal("the only attempt was rejected")
	}
	second := s.registerPlaybackAttempt(user, file)
	if second == first {
		t.Fatal("a new playback reused the previous attempt id")
	}
	if s.attemptIsCurrent(user, file, first) {
		t.Error("a report from the replaced attempt was accepted")
	}
	if !s.attemptIsCurrent(user, file, second) {
		t.Error("the current attempt was rejected")
	}
}

func TestPlaybackAttemptAcceptsClientsThatSendNone(t *testing.T) {
	s := &Server{}
	user, file := uuid.NewString(), uuid.NewString()
	s.registerPlaybackAttempt(user, file)
	if !s.attemptIsCurrent(user, file, "") {
		t.Error("a client that does not know about attempts was refused")
	}
	if !s.attemptIsCurrent(user, uuid.NewString(), uuid.NewString()) {
		t.Error("a file with no registered attempt was refused")
	}
}

// Without the hold a newer playback could register between a report's check and its write and let a stale position land
func TestPlaybackAttemptHoldBlocksARegistration(t *testing.T) {
	s := &Server{}
	user, file := uuid.NewString(), uuid.NewString()
	release := s.holdPlaybackAttempt(user, file)
	registered := make(chan struct{})
	go func() {
		s.registerPlaybackAttempt(user, file)
		close(registered)
	}()
	select {
	case <-registered:
		t.Fatal("a new playback registered while a report held its key")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("releasing the hold did not let the registration through")
	}
}

// Clients that switch file before resetting the position report the new file under the old attempt
func TestPlaybackAttemptRefusesAReportAboutAnotherFile(t *testing.T) {
	s := &Server{}
	user, watched, next := uuid.NewString(), uuid.NewString(), uuid.NewString()
	attempt := s.registerPlaybackAttempt(user, watched)

	if s.attemptIsCurrent(user, next, attempt) {
		t.Error("a report naming another file under a live attempt was accepted")
	}
	if !s.attemptIsCurrent(user, next, "") {
		t.Error("a client that sends no attempt must still be taken at face value")
	}
	if !s.attemptIsCurrent(user, next, uuid.NewString()) {
		t.Error("an attempt this server never registered must be accepted, since restarts empty the map")
	}
	if !s.attemptIsCurrent(user, watched, attempt) {
		t.Error("the file the attempt belongs to was refused")
	}
}
