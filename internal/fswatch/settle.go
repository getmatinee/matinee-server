// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Holds reported folders until their files stop changing, so a copy in progress is scanned once it is complete

package fswatch

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

const settleFilesKept = 16

// An empty folder stands for the whole library, and files keep the last changed names per folder for the readiness probe
type settler struct {
	mu      sync.Mutex
	quiet   time.Duration
	pending map[uuid.UUID]map[string]time.Time
	files   map[uuid.UUID]map[string][]string
	wake    chan struct{}
}

// No folders ask for the whole library
type settledBatch struct {
	folders   []string
	changedAt time.Time
}

func newSettler(quiet time.Duration) *settler {
	return &settler{
		quiet:   quiet,
		pending: map[uuid.UUID]map[string]time.Time{},
		files:   map[uuid.UUID]map[string][]string{},
		wake:    make(chan struct{}, 1),
	}
}

func (s *settler) touch(library uuid.UUID, folder, file string, at time.Time) {
	s.mu.Lock()
	folders := s.pending[library]
	if folders == nil {
		folders = map[string]time.Time{}
		s.pending[library] = folders
	}
	folders[folder] = at
	if file != "" {
		files := s.files[library]
		if files == nil {
			files = map[string][]string{}
			s.files[library] = files
		}
		names := files[folder]
		found := slices.Contains(names, file)
		if !found {
			names = append(names, file)
			if len(names) > settleFilesKept {
				names = names[len(names)-settleFilesKept:]
			}
			files[folder] = names
		}
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Libraries with a whole request wait for their last touch of any kind
func (s *settler) due(now time.Time, ready func([]string) bool) map[uuid.UUID]settledBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]settledBatch{}
	for library, folders := range s.pending {
		if _, whole := folders[""]; whole {
			var latest time.Time
			for _, at := range folders {
				if at.After(latest) {
					latest = at
				}
			}
			if now.Sub(latest) >= s.quiet {
				out[library] = settledBatch{changedAt: latest}
				delete(s.pending, library)
				delete(s.files, library)
			}
			continue
		}
		var released []string
		var changedAt time.Time
		for folder, at := range folders {
			if now.Sub(at) < s.quiet {
				continue
			}
			if ready != nil && !ready(s.files[library][folder]) {
				folders[folder] = now
				continue
			}
			released = append(released, folder)
			if at.After(changedAt) {
				changedAt = at
			}
			delete(folders, folder)
			delete(s.files[library], folder)
		}
		if len(folders) == 0 {
			delete(s.pending, library)
			delete(s.files, library)
		}
		if len(released) > 0 {
			sort.Strings(released)
			if len(released) > maxFolders {
				released = nil
			}
			out[library] = settledBatch{folders: released, changedAt: changedAt}
		}
	}
	return out
}

func (s *settler) next() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest time.Time
	found := false
	for _, folders := range s.pending {
		_, whole := folders[""]
		var latest time.Time
		for _, at := range folders {
			if whole {
				if at.After(latest) {
					latest = at
				}
				continue
			}
			if !found || at.Add(s.quiet).Before(earliest) {
				earliest, found = at.Add(s.quiet), true
			}
		}
		if whole && (!found || latest.Add(s.quiet).Before(earliest)) {
			earliest, found = latest.Add(s.quiet), true
		}
	}
	return earliest, found
}

func (s *settler) run(ctx context.Context, emit func(uuid.UUID, []string, time.Time)) {
	for {
		var timer *time.Timer
		var fire <-chan time.Time
		if at, ok := s.next(); ok {
			timer = time.NewTimer(time.Until(at))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
		for library, batch := range s.due(time.Now(), readyFiles) {
			emit(library, batch.folders, batch.changedAt)
		}
	}
}

func readyFiles(files []string) bool {
	return !slices.ContainsFunc(files, stillWriting)
}
