// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin problem checks for offline library storage, low disk, unwritable data directories, undeliverable mail and a full trickplay cache

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/diskspace"
	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const (
	problemCheckInterval = 5 * time.Minute
	// Writing a test file wakes a spun-down disk, so healthy directories are only tried this often
	writableCheckInterval = time.Hour
	// One missed check is a remount or a NAS waking up, two in a row is storage that is gone
	offlineChecksToRaise = 2
)

var healthProbeTimeout = 10 * time.Second

const (
	gib               = uint64(1 << 30)
	lowDiskFloor      = 5 * gib
	lowDiskShareLimit = 50 * gib
	// Volumes hovering at the line would otherwise raise and clear the problem every few minutes
	lowDiskHysteresis = gib
)

// What the checks touch on disk, replaced in tests since a hung mount or a full disk cannot be staged
var (
	statPath    = os.Stat
	readDirHead = func(path string) ([]string, error) {
		dir, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		names, err := dir.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return names, err
	}
	volumeUsage = diskspace.Of
	writableDir = transcode.EnsureWritableDir
)

type healthState struct {
	mu             sync.Mutex
	inFlight       map[string]bool
	offlineChecks  map[string]int
	lastWriteCheck time.Time
}

type dataDir struct {
	name string
	path string
}

// Paths whose earlier probe never returned get no new probe, since a stat on a dead hard mount pins its thread for good
func probeWithin[T any](ctx context.Context, h *healthState, key string, probe func() T) (T, bool) {
	var zero T
	h.mu.Lock()
	if h.inFlight == nil {
		h.inFlight = map[string]bool{}
	}
	if h.inFlight[key] {
		h.mu.Unlock()
		return zero, false
	}
	h.inFlight[key] = true
	h.mu.Unlock()
	results := make(chan T, 1)
	go func() {
		result := probe()
		h.mu.Lock()
		delete(h.inFlight, key)
		h.mu.Unlock()
		results <- result
	}()
	timer := time.NewTimer(healthProbeTimeout)
	defer timer.Stop()
	select {
	case result := <-results:
		return result, true
	case <-timer.C:
	case <-ctx.Done():
	}
	return zero, false
}

func (s *Server) startProblemChecks() {
	s.startPeriodicWorker(30*time.Second, problemCheckInterval, s.runProblemChecks)
}

func (s *Server) runProblemChecks() {
	ctx := s.bgCtx()
	s.replaceProblems(problemKindLibraryStorage, s.libraryStorageProblems(ctx))
	s.replaceProblems(problemKindDiskSpace, s.diskSpaceProblems(ctx))
	s.health.mu.Lock()
	writeDue := time.Since(s.health.lastWriteCheck) >= writableCheckInterval
	s.health.mu.Unlock()
	if writeDue || s.hasProblems(problemKindDataDir) {
		s.checkDataDirs(ctx)
	}
	s.refreshMailProblem()
	s.checkTrickplayCapacity()
}

// The SQLite database lives beside them unless PostgreSQL is used
func (s *Server) dataDirs() []dataDir {
	dirs := []dataDir{
		{"HLS cache", s.config.HLSCachePath},
		{"metadata cache", s.config.MetadataCachePath},
		{"download cache", transcode.DownloadDir(s.downloadBaseDir())},
		{"branding", s.config.BrandingPath},
		{"plugins", s.config.PluginsPath},
	}
	if backend, target, err := database.ParseURL(s.config.DatabaseURL); err == nil && backend == database.BackendSQLite {
		dirs = append(dirs, dataDir{"database", filepath.Dir(target)})
	}
	kept := dirs[:0]
	for _, d := range dirs {
		if d.path != "" {
			kept = append(kept, d)
		}
	}
	return kept
}

// Creates the directories as it goes, which is why the first pass runs before the transcoder starts
func (s *Server) checkDataDirs(ctx context.Context) {
	s.health.mu.Lock()
	s.health.lastWriteCheck = time.Now()
	s.health.mu.Unlock()
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	var problems []Problem
	for _, d := range s.dataDirs() {
		err, answered := probeWithin(ctx, &s.health, "write:"+d.path, func() error { return writableDir(d.path) })
		if answered && err == nil {
			continue
		}
		if !answered {
			err = errors.New("the directory did not respond")
		}
		problems = append(problems, Problem{
			ID: "data_dir:" + d.path, Level: "error", Kind: problemKindDataDir, Code: "problems.dataDirNotWritable",
			Params: map[string]string{"path": d.path, "uid": uid, "gid": gid},
			Log:    fsdiag.WriteError("write to "+d.name+" directory", d.path, err),
		})
	}
	// Without its cache the driver recompiles the CUDA kernels on every ffmpeg start, which is slow but not broken
	if cudaCache := os.Getenv("CUDA_CACHE_PATH"); cudaCache != "" {
		err, answered := probeWithin(ctx, &s.health, "write:"+cudaCache, func() error { return writableDir(cudaCache) })
		if !answered || err != nil {
			problems = append(problems, Problem{
				ID: "data_dir:" + cudaCache, Level: "warn", Kind: problemKindDataDir, Code: "problems.cudaCacheNotWritable",
				Params: map[string]string{"path": cudaCache, "uid": uid, "gid": gid},
				Log:    fsdiag.WriteError("write to the CUDA JIT cache", cudaCache, err),
			})
		}
	}
	s.replaceProblems(problemKindDataDir, problems)
}

type rootState struct {
	err   error
	empty bool
}

type libraryFolder struct {
	library uuid.UUID
	name    string
	root    string
}

func (s *Server) libraryFolders(ctx context.Context) ([]libraryFolder, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.name, lp.path FROM libraries l JOIN library_paths lp ON lp.library_id = l.id ORDER BY l.name, lp.path`)
	if err != nil {
		return nil, err
	}
	var folders []libraryFolder
	err = scanRows(rows, func(rows *sql.Rows) error {
		var f libraryFolder
		var path string
		if err := rows.Scan(&f.library, &f.name, &path); err != nil {
			return err
		}
		f.root = mediapath.Resolve(s.config.MediaPath, path)
		folders = append(folders, f)
		return nil
	})
	return folders, err
}

// Roots that are empty while the library holds files below them count as offline, like an unmounted network share
func (s *Server) libraryStorageProblems(ctx context.Context) []Problem {
	folders, err := s.libraryFolders(ctx)
	if err != nil {
		return s.keepProblems(problemKindLibraryStorage)
	}

	var problems []Problem
	raised := map[uuid.UUID]bool{}
	for _, r := range folders {
		resolved := r.root
		state, answered := probeWithin(ctx, &s.health, "root:"+resolved, func() rootState {
			info, err := statPath(resolved)
			if err != nil {
				return rootState{err: err}
			}
			if !info.IsDir() {
				return rootState{err: errors.New("the path is not a directory")}
			}
			names, err := readDirHead(resolved)
			return rootState{err: err, empty: len(names) == 0}
		})
		reason := ""
		switch {
		case !answered:
			reason = "the storage did not respond"
		case state.err != nil:
			reason = state.err.Error()
		case state.empty && s.libraryHasFilesUnder(ctx, r.library, resolved):
			reason = "the folder is empty although the library has files in it, so the share is probably not mounted"
		}
		key := r.library.String() + ":" + resolved
		s.health.mu.Lock()
		if s.health.offlineChecks == nil {
			s.health.offlineChecks = map[string]int{}
		}
		if reason == "" {
			delete(s.health.offlineChecks, key)
		} else {
			s.health.offlineChecks[key]++
		}
		checks := s.health.offlineChecks[key]
		s.health.mu.Unlock()
		if checks < offlineChecksToRaise || raised[r.library] {
			continue
		}
		raised[r.library] = true
		problems = append(problems, Problem{
			ID: "library_storage:" + r.library.String(), Level: "error", Kind: problemKindLibraryStorage, Code: "problems.libraryStorageOffline",
			Params: map[string]string{"library": r.name, "path": resolved},
			Log:    fmt.Sprintf("Storage of library %q is offline at %s: %s", r.name, resolved, reason),
		})
	}
	return problems
}

func (s *Server) libraryHasFilesUnder(ctx context.Context, library uuid.UUID, root string) bool {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM media_files mf JOIN media m ON m.id = mf.media_id
			WHERE m.library_id = $1 AND mf.file_path LIKE $2 ESCAPE '\'
		)`, library, database.PathPrefixPattern(mediapath.Relative(s.config.MediaPath, root))).Scan(&exists)
	return err == nil && exists
}

type volumeState struct {
	usage diskspace.Usage
	err   error
}

// One problem per volume however many data directories share it, named after the first of them
func (s *Server) diskSpaceProblems(ctx context.Context) []Problem {
	active := map[string]bool{}
	byPath := map[string]Problem{}
	for _, p := range s.keepProblems(problemKindDiskSpace) {
		active[p.ID] = true
		byPath[p.Params["path"]] = p
	}
	var unanswered []Problem
	var problems []Problem
	seen := map[string]bool{}
	for _, d := range s.dataDirs() {
		state, answered := probeWithin(ctx, &s.health, "volume:"+d.path, func() volumeState {
			usage, err := volumeUsage(d.path)
			return volumeState{usage: usage, err: err}
		})
		if !answered || state.err != nil {
			// Full disks are often too busy to answer, which must not take their warning away
			if p, ok := byPath[d.path]; ok {
				unanswered = append(unanswered, p)
			}
			continue
		}
		if seen[state.usage.Volume] {
			continue
		}
		seen[state.usage.Volume] = true
		id := "disk_space:" + state.usage.Volume
		margin := uint64(0)
		if active[id] {
			margin = lowDiskHysteresis
		}
		if !lowDiskSpace(state.usage.Free, state.usage.Total, margin) {
			continue
		}
		problems = append(problems, Problem{
			ID: id, Level: "error", Kind: problemKindDiskSpace, Code: "problems.diskSpaceLow",
			Params: map[string]string{
				"path":        d.path,
				"free_bytes":  strconv.FormatUint(state.usage.Free, 10),
				"total_bytes": strconv.FormatUint(state.usage.Total, 10),
			},
			Log: fmt.Sprintf("Only %.1f GiB of %.1f GiB are free on the volume holding %s", float64(state.usage.Free)/float64(gib), float64(state.usage.Total)/float64(gib), d.path),
		})
	}
	for _, p := range unanswered {
		if !seen[strings.TrimPrefix(p.ID, "disk_space:")] {
			problems = append(problems, p)
		}
	}
	return problems
}

// Fixed floor for every disk plus a share limit only for small ones, so a large volume never warns at 96 percent full
func lowDiskSpace(free, total, margin uint64) bool {
	if free < lowDiskFloor+margin {
		return true
	}
	return total > 0 && free < total/20+margin && free < lowDiskShareLimit+margin
}

// Tracks the newest attempted message, so a later send, a retry reset or deleting the message clears it
func (s *Server) refreshMailProblem() {
	settings, err := s.fetchEmailSettingsFromDB()
	if err != nil {
		return
	}
	var problems []Problem
	if settings.Enabled {
		var status, lastError string
		err := s.db.QueryRowContext(s.bgCtx(), `
			SELECT status, last_error FROM email_outbox WHERE attempts > 0 ORDER BY created_at DESC LIMIT 1
		`).Scan(&status, &lastError)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err == nil && status != mailStatusSent {
			problems = append(problems, Problem{
				ID: "email_delivery", Level: "warn", Kind: problemKindEmail, Code: "problems.mailDeliveryFailing",
				Params: map[string]string{"error": lastError},
				Log:    "Mail delivery is failing: " + lastError,
			})
		}
	}
	s.replaceProblems(problemKindEmail, problems)
}

// Only a sweep that stopped at the cap with files left raises the problem, so a cache that is merely full stays quiet
func (s *Server) checkTrickplayCapacity() {
	state := s.loadPregenState()
	maxBytes := s.trickplayCacheMaxBytes()
	if state.LeftAtCapacity <= 0 || maxBytes <= 0 || !s.currentJobsSettings().TrickplayPregenEnabled {
		s.replaceProblems(problemKindTrickplayCache, nil)
		return
	}
	size, err := s.trickplayCacheBytes(s.bgCtx())
	if err != nil {
		return
	}
	if size < maxBytes/10*9 {
		s.replaceProblems(problemKindTrickplayCache, nil)
		return
	}
	s.replaceProblems(problemKindTrickplayCache, []Problem{{
		ID: "trickplay_cache_full", Level: "warn", Kind: problemKindTrickplayCache, Code: "problems.trickplayCacheFull",
		Params: map[string]string{
			"used_bytes": strconv.FormatInt(size, 10),
			"cap_bytes":  strconv.FormatInt(maxBytes, 10),
			"left":       strconv.Itoa(state.LeftAtCapacity),
		},
		Log: fmt.Sprintf("The trickplay cache is at its cap, %d files still have no previews", state.LeftAtCapacity),
	}})
}

// The problems a check already raised, for a round whose own reading failed and so must not clear them
func (s *Server) keepProblems(owner string) []Problem {
	s.problems.mu.Lock()
	defer s.problems.mu.Unlock()
	return append([]Problem(nil), s.problems.owners[owner]...)
}
