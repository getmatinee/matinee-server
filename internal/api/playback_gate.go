// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Remembers the last stored progress report so a heartbeat that only moves the playhead can be dropped, since SQLite has one writer

package api

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Must stay well under activeStreamsWindow, because a skipped report does not move updated_at
const playbackWriteInterval = 10 * time.Second

// Only bounds the tracked sessions of a server that has been up for months
const playbackGateLimit = 4096

// Everything the row holds besides the playhead and timestamps, so a matching heartbeat changes nothing a reader sees
type playbackMark struct {
	at        time.Time
	deviceID  string
	attemptID string
	paused    bool
	durable   bool
	watched   bool
}

type playbackGate struct {
	mu      sync.Mutex
	marks   map[playEventKey]playbackMark
	playing map[string]uuid.UUID
	holds   [64]sync.Mutex
}

func (g *playbackGate) holdDevice(userID uuid.UUID, deviceID string) func() {
	if deviceID == "" {
		return func() {}
	}
	lock := &g.holds[attemptShard(userID.String()+"|"+deviceID)]
	lock.Lock()
	return lock.Unlock
}

// Bookkeeping changes are due at once and plain heartbeats once per interval, and a true answer counts as written
func (g *playbackGate) writeDue(key playEventKey, mark playbackMark, terminal bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.marks == nil {
		g.marks = map[playEventKey]playbackMark{}
	}
	if terminal {
		delete(g.marks, key)
		return true
	}
	if len(g.marks) > playbackGateLimit {
		g.sweepLocked(mark.at)
	}
	previous, known := g.marks[key]
	playing, tracked := g.playing[key.userID.String()+"|"+mark.deviceID]
	sameFile := mark.deviceID == "" || !tracked || playing == key.fileID
	if known && sameFile && previous.deviceID == mark.deviceID && previous.attemptID == mark.attemptID && previous.paused == mark.paused &&
		previous.durable == mark.durable && previous.watched == mark.watched &&
		mark.at.Sub(previous.at) < playbackWriteInterval {
		return false
	}
	g.marks[key] = mark
	return true
}

func (g *playbackGate) forgetFile(userID, fileID uuid.UUID) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := playEventKey{userID: userID, fileID: fileID}
	mark := g.marks[key]
	delete(g.marks, key)
	return mark.attemptID
}

// Only a file switch can leave the user's other rows on that device still active
func (g *playbackGate) switchedFile(userID uuid.UUID, deviceID string, fileID uuid.UUID) bool {
	if deviceID == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.playing == nil {
		g.playing = map[string]uuid.UUID{}
	}
	deviceKey := userID.String() + "|" + deviceID
	if g.playing[deviceKey] == fileID {
		return false
	}
	g.playing[deviceKey] = fileID
	return true
}

// Writes that go around the report path, such as marking a season watched, leave rows the marks do not describe
func (g *playbackGate) forget(userID uuid.UUID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key := range g.marks {
		if key.userID == userID {
			delete(g.marks, key)
		}
	}
	for device := range g.playing {
		if strings.HasPrefix(device, userID.String()+"|") {
			delete(g.playing, device)
		}
	}
}

func (g *playbackGate) sweepLocked(now time.Time) {
	for key, mark := range g.marks {
		if now.Sub(mark.at) > playbackWriteInterval {
			delete(g.marks, key)
		}
	}
}
