// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package scanner indexes library files, fills their metadata and owns the library job queue and scan scheduler
package scanner

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/fswatch"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/google/uuid"
)

// Shared handles as concrete types, and function fields for what the api package owns
type Deps struct {
	DB     *sql.DB
	Config *config.Config
	Emit   func(event string, payload map[string]any)

	DebugEnabled               func() bool
	LogDebug                   func(format string, args ...any)
	LoadLibrary                func(id uuid.UUID) (*models.Library, error)
	RelativeFromMediaRoot      func(path string) string
	AssetURLFromPath           func(baseDir, candidate string) *string
	MetadataSettingsForLibrary func(library *models.Library) models.MetadataSettings
	NewMetadataApplyContext    func(ctx context.Context, settings models.MetadataSettings) metadata.ApplyContext
	CurrentScannerSettings     func() models.ScannerSettings
	WriteEpisodeNFOFromDB      func(episodeID uuid.UUID)
	EnrichMatchedMedia         func(ctx context.Context, mediaID uuid.UUID) error
	NotifySchedules            func()
	BroadcastJobByID           func(id uuid.UUID)
	AlertCoded                 func(level, message, code string, params map[string]string)
	JobActivatedAt             func(jobID string) (time.Time, bool)
	MarkJobActivated           func(jobID string)
	WatchChanged               func()
	MergeBookSeries            func(tx *sql.Tx, libraryID uuid.UUID, from, to string) error
	RewriteBookSeriesNFOs      func(libraryID uuid.UUID, name string)
	LibraryChanged             func(libraryID uuid.UUID)
	SyncPluginLibrary          func(ctx context.Context, pluginID, key string, report func(progress int, item string), logf func(line string)) (plugins.LibraryChanges, error)
}

type Scanner struct {
	deps            Deps
	quit            chan struct{}
	ctx             context.Context
	cancel          context.CancelCauseFunc
	stopOnce        sync.Once
	workers         sync.WaitGroup
	claimMu         sync.Mutex
	running         map[uuid.UUID]jobClaim
	cancels         map[uuid.UUID]context.CancelCauseFunc
	progressMu      sync.Mutex
	progressWritten map[uuid.UUID]time.Time
	logMu           sync.Mutex
	jobLogs         map[uuid.UUID]*runningJobLog
	watchMu         sync.Mutex
	watcher         *fswatch.Watcher
	watchLibraries  []watchedLibrary
	watchStopped    bool
	watchReload     chan struct{}
}

var errServerStopping = errors.New("server is shutting down")
var errCancelledByAdmin = errors.New("cancelled by an administrator")

// Jobs notice the cancellation at their next file or provider call, normally well under a second
const stopTimeout = 30 * time.Second

func New(deps Deps) *Scanner {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Scanner{
		deps:            deps,
		quit:            make(chan struct{}),
		ctx:             ctx,
		cancel:          cancel,
		running:         map[uuid.UUID]jobClaim{},
		cancels:         map[uuid.UUID]context.CancelCauseFunc{},
		progressWritten: map[uuid.UUID]time.Time{},
		jobLogs:         map[uuid.UUID]*runningJobLog{},
		watchReload:     make(chan struct{}, 1),
	}
}

func (r *Scanner) Start() {
	r.resetStaleRunningJobs()
	workers := max(r.deps.Config.JobWorkers, 1)
	r.workers.Add(workers + 2)
	for range workers {
		go func() {
			defer r.workers.Done()
			r.loop()
		}()
	}
	go func() {
		defer r.workers.Done()
		r.autoScanLoop()
	}()
	go func() {
		defer r.workers.Done()
		r.watchLoop()
	}()
}

// Cancels every running job, so it ends as cancelled instead of being retried at boot, and waits at most stopTimeout
func (r *Scanner) Stop() bool {
	r.stopOnce.Do(func() {
		close(r.quit)
		r.cancel(errServerStopping)
	})
	done := make(chan struct{})
	go func() {
		r.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(stopTimeout):
		r.deps.LogDebug("job runner: workers still busy after %s, not waiting any longer", stopTimeout)
		return false
	}
}

// Reports false once a worker claimed the job, which then has to be stopped as a running one
func (r *Scanner) CancelPendingJob(ctx context.Context, jobID uuid.UUID) bool {
	result, err := r.deps.DB.ExecContext(ctx, `
		UPDATE library_jobs SET status = 'cancelled', completed_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND status = 'pending'`, jobID)
	if err != nil {
		r.deps.LogDebug("job runner: could not cancel the waiting job %s: %v", jobID, err)
		return false
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false
	}
	r.deps.BroadcastJobByID(jobID)
	r.deps.NotifySchedules()
	return true
}

// Reports whether a job was running under that id, and the job marks itself cancelled once it returns
func (r *Scanner) CancelJob(jobID uuid.UUID) bool {
	r.claimMu.Lock()
	cancel, ok := r.cancels[jobID]
	r.claimMu.Unlock()
	if ok {
		cancel(errCancelledByAdmin)
	}
	return ok
}
