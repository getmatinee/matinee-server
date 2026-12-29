// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Change detection for the library folders, which turns the folders that settled into partial scans

package scanner

import (
	"context"
	"fmt"
	"time"

	"github.com/getmatinee/matinee-server/internal/fswatch"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/google/uuid"
)

// How a library follows changes. Mode is off when a switch says so, and FS names the file system a poll was chosen for
type LibraryWatch struct {
	LibraryID   uuid.UUID `json:"library_id"`
	LibraryName string    `json:"library_name"`
	Mode        string    `json:"mode"`
	Reason      string    `json:"reason,omitempty"`
	FS          string    `json:"fs,omitempty"`
	Folders     int       `json:"folders"`
	Needed      int       `json:"needed,omitempty"`
}

type watchedLibrary struct {
	id   uuid.UUID
	name string
	off  string
}

// Libraries follow folder changes unless their saved flag says no
func libraryDetectsChanges(advanced []byte) bool {
	on, ok := settingsval.JSONMap(advanced)["change_detection"].(bool)
	return !ok || on
}

func (r *Scanner) ReloadWatches() {
	select {
	case r.watchReload <- struct{}{}:
	default:
	}
}

func (r *Scanner) watchLoop() {
	r.reconcileWatches()
	for {
		select {
		case <-r.quit:
			r.watchMu.Lock()
			watcher := r.watcher
			r.watcher = nil
			r.watchStopped = true
			r.watchMu.Unlock()
			if watcher != nil {
				watcher.Close()
			}
			return
		case <-r.watchReload:
			r.reconcileWatches()
		}
	}
}

// The watcher exists only while a root is followed, so a server with detection off holds no inotify instance
func (r *Scanner) reconcileWatches() {
	settings := r.deps.CurrentScannerSettings()
	roots, libraries, err := r.watchTargets(r.ctx, settings.ChangeDetectionEnabled())
	if err != nil {
		r.deps.LogDebug("change detection: could not read the library folders: %v", err)
		return
	}
	r.watchMu.Lock()
	if r.watchStopped {
		r.watchMu.Unlock()
		return
	}
	r.watchLibraries = libraries
	watcher := r.watcher
	var retired *fswatch.Watcher
	switch {
	case len(roots) == 0 && watcher != nil:
		retired, r.watcher, watcher = watcher, nil, nil
	case len(roots) > 0 && watcher == nil:
		watcher = fswatch.New(fswatch.Options{Changed: r.watchChanged, StateChanged: r.watchStateChanged, Logf: r.watchLogf})
		r.watcher = watcher
	}
	r.watchMu.Unlock()
	if retired != nil {
		retired.Close()
	}
	if watcher != nil {
		watcher.Update(roots, time.Duration(settings.ChangeDetectionPollMinutes)*time.Minute)
	}
	r.watchStateChanged()
}

func (r *Scanner) watchTargets(ctx context.Context, enabled bool) ([]fswatch.Root, []watchedLibrary, error) {
	rows, err := r.deps.DB.QueryContext(ctx, `
		SELECT l.id, l.name, l.library_type, l.advanced_settings, COALESCE(lp.path, '')
		FROM libraries l
		LEFT JOIN library_paths lp ON lp.library_id = l.id
		WHERE l.plugin_id IS NULL
		ORDER BY l.sort_order, l.name, l.id, lp.priority
	`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var roots []fswatch.Root
	var libraries []watchedLibrary
	for rows.Next() {
		var id uuid.UUID
		var name, libraryType, path string
		var advanced []byte
		if err := rows.Scan(&id, &name, &libraryType, &advanced, &path); err != nil {
			return nil, nil, err
		}
		if len(libraries) == 0 || libraries[len(libraries)-1].id != id {
			lib := watchedLibrary{id: id, name: name}
			if !enabled {
				lib.off = "disabled"
			} else if !libraryDetectsChanges(advanced) {
				lib.off = "library_off"
			}
			libraries = append(libraries, lib)
		}
		if path == "" || libraries[len(libraries)-1].off != "" {
			continue
		}
		roots = append(roots, fswatch.Root{Library: id, LibraryType: libraryType, Path: mediapath.Resolve(r.deps.Config.MediaPath, path)})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return roots, libraries, nil
}

// One entry per library in their display order, with the root in the worst state standing for the library. Nil once stopped
func (r *Scanner) WatchStatus() []LibraryWatch {
	r.watchMu.Lock()
	stopped, watcher, libraries := r.watchStopped, r.watcher, r.watchLibraries
	r.watchMu.Unlock()
	if stopped {
		return nil
	}
	byLibrary := map[uuid.UUID][]fswatch.State{}
	if watcher != nil {
		for _, state := range watcher.States() {
			byLibrary[state.Library] = append(byLibrary[state.Library], state)
		}
	}
	out := make([]LibraryWatch, 0, len(libraries))
	for _, lib := range libraries {
		entry := LibraryWatch{LibraryID: lib.id, LibraryName: lib.name, Mode: "off", Reason: lib.off}
		if lib.off == "" {
			states := byLibrary[lib.id]
			if len(states) == 0 {
				continue
			}
			worst := states[0]
			for _, state := range states {
				entry.Folders += state.Folders
				if watchRank(state.Mode) < watchRank(worst.Mode) {
					worst = state
				}
			}
			entry.Mode, entry.Reason, entry.FS, entry.Needed = string(worst.Mode), worst.Reason, worst.FS, worst.Needed
		}
		out = append(out, entry)
	}
	return out
}

func watchRank(mode fswatch.Mode) int {
	switch mode {
	case fswatch.Unavailable:
		return 0
	case fswatch.Poll:
		return 1
	case fswatch.Starting:
		return 2
	}
	return 3
}

// SQLite answers a busy writer after its timeout, so a request is tried again a few times before it is dropped
func (r *Scanner) watchChanged(library uuid.UUID, folders []string, changedAt time.Time) {
	units := make([]string, 0, len(folders))
	for _, folder := range folders {
		units = append(units, r.deps.RelativeFromMediaRoot(folder))
	}
	for attempt := 1; ; attempt++ {
		_, added, err := r.EnqueueScan(r.ctx, library, ScanRequest{Source: "changes", Paths: units, ChangedAt: changedAt})
		if err == nil {
			if added {
				r.deps.LogDebug("change detection: queued a scan of library %s for %d folders", library, len(units))
			}
			return
		}
		if r.ctx.Err() != nil || attempt == 3 {
			logbuffer.Log("warn", "backend", fmt.Sprintf("Could not queue the scan for changed folders of library %s: %v", library, err))
			return
		}
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (r *Scanner) watchStateChanged() {
	if r.deps.WatchChanged != nil {
		r.deps.WatchChanged()
	}
}

func (r *Scanner) watchLogf(level, format string, args ...any) {
	if level == "debug" {
		r.deps.LogDebug("change detection: "+format, args...)
		return
	}
	logbuffer.Log(level, "backend", fmt.Sprintf(format, args...))
}
