// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tells a damaged source from the end of a title, and keeps the place for the next session of the same file

package transcode

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

// Subtitles and sound may outlast the picture by less than this many seconds without the file being damaged
const damageTolerance = 60.0

// Shares that fail for a moment must not keep a file refused for long
const damageMemory = 10 * time.Minute

var ErrSourceDamaged = errors.New("the source ends before its stated length")

type sourceDamage struct {
	stamp string
	at    float64
	noted time.Time
}

// Packets near the stated end prove the length, so without any of them the container names a length the file never had
func (s *Session) damagedAt() (float64, bool) {
	segCap := int(s.videoSegCap.Load())
	if s.Remux || segCap <= 0 {
		return 0, false
	}
	end := s.videoLastPTS
	if end <= 0 {
		if s.audioLastPTS > 0 {
			return 0, false
		}
		end = s.Duration
	}
	at := s.segmentStart(segCap)
	return at, end-at > damageTolerance
}

// Only containers that write their length into the header can state one they do not hold. Others are measured or estimated
func (e trackEnds) breakOff(info *MediaInfo) bool {
	format := strings.ToLower(info.FormatName)
	stated := strings.Contains(format, "matroska") || strings.Contains(format, "mp4")
	return stated && e.videoLastPTS > 0 && info.Duration-e.lastPTS > damageTolerance
}

// Why there is no segment behind the last one the encoders could write
func (s *Session) pastEndError() error {
	at, damaged := s.damagedAt()
	if !damaged {
		return ErrSegmentPastEnd
	}
	s.manager.noteDamage(s.InputPath, s.sourceStamp, at)
	return fmt.Errorf("%w, the picture stops at %s of %s", ErrSourceDamaged, clock(at), clock(s.Duration))
}

func clock(seconds float64) string {
	return (time.Duration(seconds) * time.Second).String()
}

func (m *Manager) noteDamage(path, stamp string, at float64) {
	if stamp == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	known, ok := m.damaged[path]
	if ok && known.stamp == stamp && known.at <= at && time.Since(known.noted) < damageMemory {
		return
	}
	if m.damaged == nil {
		m.damaged = map[string]sourceDamage{}
	}
	for other, damage := range m.damaged {
		if time.Since(damage.noted) >= damageMemory {
			delete(m.damaged, other)
		}
	}
	m.damaged[path] = sourceDamage{stamp: stamp, at: at, noted: time.Now()}
	logbuffer.Logf("warn", "transcode", "%s is damaged or incomplete, its picture stops at %s", path, clock(at))
}

// The second at which an earlier session found the file damaged
func (m *Manager) KnownDamage(path string) (float64, bool) {
	m.mu.Lock()
	damage, ok := m.damaged[path]
	m.mu.Unlock()
	if !ok || time.Since(damage.noted) >= damageMemory {
		return 0, false
	}
	stamp, err := renderSource(path)
	return damage.at, err == nil && stamp == damage.stamp
}
