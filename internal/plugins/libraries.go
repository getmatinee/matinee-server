// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Host API behind the libraries scope, which lets a plugin fill series libraries with videos another server holds

package plugins

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/google/uuid"
)

// Folder is where the files of the other server lie on this one, or empty when they come over the network
type LibrarySpec struct {
	Key         string            `json:"key"`
	Name        string            `json:"name"`
	BaseURL     string            `json:"baseUrl"`
	Folder      string            `json:"folder"`
	Headers     map[string]string `json:"headers"`
	Insecure    bool              `json:"insecure"`
	Square      bool              `json:"squarePosters"`
	NewestFirst bool              `json:"newestFirst"`
}

// Pictures are addresses on the other server. Outside a library of square covers a poster wider than a cover is put whole on a blurred background
type LibrarySeries struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Overview string `json:"overview"`
	Poster   string `json:"poster"`
	Backdrop string `json:"backdrop"`
}

type LibrarySubtitle struct {
	Language string `json:"language"`
	URL      string `json:"url"`
	Forced   bool   `json:"forced"`
}

// Index is the number of the stream in the file
type LibraryAudio struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec"`
	Language string `json:"language"`
}

// Date is YYYY-MM-DD and orders the episodes of a season. Added and Version are unix seconds, and a new Version marks a new file
type LibraryEpisode struct {
	ID         string            `json:"id"`
	Season     int               `json:"season"`
	Title      string            `json:"title"`
	Overview   string            `json:"overview"`
	Date       string            `json:"date"`
	Added      int64             `json:"added"`
	Version    int64             `json:"version"`
	Duration   float64           `json:"duration"`
	URL        string            `json:"url"`
	File       string            `json:"file"`
	Size       int64             `json:"size"`
	Image      string            `json:"image"`
	VideoCodec string            `json:"videoCodec"`
	Width      int               `json:"width"`
	Height     int               `json:"height"`
	Audio      []LibraryAudio    `json:"audio"`
	Subtitles  []LibrarySubtitle `json:"subtitles"`
}

type LibraryBatch struct {
	Series   LibrarySeries    `json:"series"`
	Episodes []LibraryEpisode `json:"episodes"`
}

// Local counts the episodes of a batch that are read from the folder instead of over the network
type LibraryChanges struct {
	Added    int `json:"added"`
	Replaced int `json:"replaced"`
	Removed  int `json:"removed"`
	Local    int `json:"local"`
}

func (c *LibraryChanges) add(other LibraryChanges) {
	c.Added += other.Added
	c.Replaced += other.Replaced
	c.Removed += other.Removed
	c.Local += other.Local
}

// The catalog behind the API, which the scanner implements because it owns the rows of every library
type LibraryStore interface {
	OpenPluginLibrary(ctx context.Context, pluginID string, spec LibrarySpec) (id uuid.UUID, created bool, err error)
	StorePluginEpisodes(ctx context.Context, library uuid.UUID, source string, batch LibraryBatch) (LibraryChanges, error)
	PrunePluginEpisodes(ctx context.Context, library uuid.UUID, keep []string) (LibraryChanges, error)
	PluginEpisodeFiles(ctx context.Context, library uuid.UUID) (map[string]string, error)
	RequestPluginSync(ctx context.Context, library uuid.UUID, asked bool) (bool, error)
}

type openLibrary struct {
	id      uuid.UUID
	source  string
	changes LibraryChanges
}

// Ids become folder and file names, so they hold nothing a path could trip over
var libraryIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}$`)

func validLibraryIDs(batch LibraryBatch) error {
	if !libraryIDPattern.MatchString(batch.Series.ID) {
		return fmt.Errorf("invalid series id %q", batch.Series.ID)
	}
	if strings.TrimSpace(batch.Series.Title) == "" {
		return fmt.Errorf("series %s has no title", batch.Series.ID)
	}
	for _, episode := range batch.Episodes {
		if !libraryIDPattern.MatchString(episode.ID) {
			return fmt.Errorf("invalid episode id %q", episode.ID)
		}
		if episode.Date != "" {
			if _, err := time.Parse(time.DateOnly, episode.Date); err != nil {
				return fmt.Errorf("episode %s has the invalid date %q", episode.ID, episode.Date)
			}
		}
	}
	return nil
}

// Streams last as long as somebody watches, so only the wait for an answer is limited
func streamClient(insecure bool) *http.Client {
	transport := guardedTransport(insecure)
	transport.ResponseHeaderTimeout = httpFetchTimeout
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport, CheckRedirect: remotemedia.SameHostOnly}
}

func (i *Instance) installLibraryAPI(host *goja.Object) {
	store := i.manager.deps.Libraries
	if !i.manifest.HasScope("libraries") || store == nil {
		return
	}
	libraries := i.vm.NewObject()

	_ = libraries.Set("open", func(def map[string]any) (map[string]any, error) {
		var spec LibrarySpec
		if err := decodeInto(def, &spec); err != nil {
			return nil, fmt.Errorf("invalid library: %w", err)
		}
		spec.Key, spec.Name = strings.TrimSpace(spec.Key), strings.TrimSpace(spec.Name)
		if !libraryIDPattern.MatchString(spec.Key) || len(spec.Key) > 64 {
			return nil, fmt.Errorf("invalid library key %q", spec.Key)
		}
		if spec.Name == "" || len([]rune(spec.Name)) > 255 {
			return nil, errors.New("the library needs a name of at most 255 characters")
		}
		if base, err := url.Parse(spec.BaseURL); err != nil || base.Host == "" || base.Scheme != "http" && base.Scheme != "https" {
			return nil, errors.New("only http(s) addresses are allowed")
		}
		folder, found, err := i.manager.deps.MediaFolder(strings.TrimSpace(spec.Folder))
		if err != nil {
			return nil, err
		}
		id, created, err := store.OpenPluginLibrary(i.ctx, i.manifest.ID, spec)
		if err != nil {
			return nil, err
		}
		source := i.manifest.ID + "/" + spec.Key
		remotemedia.Register(source, remotemedia.Source{BaseURL: spec.BaseURL, Folder: folder, Headers: spec.Headers, Client: streamClient(spec.Insecure)})
		i.mu.Lock()
		i.libraries[spec.Key] = &openLibrary{id: id, source: source}
		i.mu.Unlock()
		return map[string]any{"id": id.String(), "created": created, "folderFound": found}, nil
	})

	_ = libraries.Set("remove", func(key string) error {
		library, err := i.openedLibrary(key)
		if err != nil {
			return err
		}
		if err := i.manager.deps.RemoveLibrary(library.id); err != nil {
			return err
		}
		i.closeLibrary(key)
		return nil
	})

	_ = libraries.Set("put", func(key string, def map[string]any) (map[string]any, error) {
		library, err := i.openedLibrary(key)
		if err != nil {
			return nil, err
		}
		var batch LibraryBatch
		if err := decodeInto(def, &batch); err != nil {
			return nil, fmt.Errorf("invalid episodes: %w", err)
		}
		if err := validLibraryIDs(batch); err != nil {
			return nil, err
		}
		changes, err := store.StorePluginEpisodes(i.ctx, library.id, library.source, batch)
		library.changes.add(changes)
		return map[string]any{"added": changes.Added, "replaced": changes.Replaced, "local": changes.Local}, err
	})

	// An empty list is far more often a failed answer than an emptied server, so it removes nothing
	_ = libraries.Set("prune", func(key string, keep []string) (int, error) {
		library, err := i.openedLibrary(key)
		if err != nil {
			return 0, err
		}
		if len(keep) == 0 {
			return 0, errors.New("prune needs the ids to keep")
		}
		changes, err := store.PrunePluginEpisodes(i.ctx, library.id, keep)
		library.changes.add(changes)
		return changes.Removed, err
	})

	_ = libraries.Set("files", func(key string) (map[string]any, error) {
		library, err := i.openedLibrary(key)
		if err != nil {
			return nil, err
		}
		files, err := store.PluginEpisodeFiles(i.ctx, library.id)
		out := make(map[string]any, len(files))
		for episode, file := range files {
			out[episode] = file
		}
		return out, err
	})

	// Unless somebody asked for it, the sync honours the change detection switch of the library
	_ = libraries.Set("sync", func(key string, opts map[string]any) (bool, error) {
		library, err := i.openedLibrary(key)
		if err != nil {
			return false, err
		}
		asked, _ := opts["asked"].(bool)
		return store.RequestPluginSync(i.ctx, library.id, asked)
	})

	_ = libraries.Set("onSync", func(fn goja.Callable) {
		i.mu.Lock()
		i.syncHook = fn
		i.mu.Unlock()
	})

	_ = host.Set("libraries", libraries)
}

func (i *Instance) openedLibrary(key string) (*openLibrary, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	library, ok := i.libraries[key]
	if !ok {
		return nil, fmt.Errorf("library %q is not open", key)
	}
	return library, nil
}

func (i *Instance) closeLibrary(key string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if library, ok := i.libraries[key]; ok {
		remotemedia.Unregister(library.source)
		delete(i.libraries, key)
	}
}

func (i *Instance) closeLibraries() {
	i.mu.Lock()
	keys := make([]string, 0, len(i.libraries))
	for key := range i.libraries {
		keys = append(keys, key)
	}
	i.mu.Unlock()
	for _, key := range keys {
		i.closeLibrary(key)
	}
}

// True while the running plugin lists the library, which it would create again after a removal
func (m *Manager) FillsLibrary(pluginID, key string) bool {
	inst, ok := m.instance(pluginID)
	if !ok {
		return false
	}
	_, err := inst.openedLibrary(key)
	return err == nil
}

func (m *Manager) instance(pluginID string) (*Instance, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inst, ok := m.instances[pluginID]
	return inst, ok
}

// Done ends the run, Progress is a percentage and Message one line for the log of the job
type syncStep struct {
	Done     bool   `json:"done"`
	Progress int    `json:"progress"`
	Item     string `json:"item"`
	Message  string `json:"message"`
}

type stepResult struct {
	answer syncStep
	stored LibraryChanges
	err    error
}

const syncRestarts = 10

// Shortened by tests
var syncRestartWait = 15 * time.Second

// Asks the plugin for one step after the other, so its settings stay usable meanwhile. Saving them restarts the plugin and with it the run
func (m *Manager) SyncLibrary(ctx context.Context, pluginID, key string, report func(progress int, item string), logf func(line string)) (LibraryChanges, error) {
	var total LibraryChanges
	for restart := 0; ; restart++ {
		inst, err := m.awaitLibrary(ctx, pluginID, key)
		if err != nil {
			return total, err
		}
		changes, err := inst.syncLibrary(ctx, key, report, logf)
		total.add(changes)
		if !errors.Is(err, ErrPluginNotRunning) || restart == syncRestarts || ctx.Err() != nil {
			return total, err
		}
		logf("The plugin was restarted, so the sync starts over")
	}
}

func (m *Manager) awaitLibrary(ctx context.Context, pluginID, key string) (*Instance, error) {
	deadline := time.Now().Add(syncRestartWait)
	for {
		if inst, ok := m.instance(pluginID); ok && inst.ctx.Err() == nil {
			if _, err := inst.openedLibrary(key); err == nil {
				return inst, nil
			}
			return nil, fmt.Errorf("%s no longer lists this library, or its settings are not complete", inst.manifest.Name)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the plugin %s is not running", pluginID)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (i *Instance) syncLibrary(ctx context.Context, key string, report func(progress int, item string), logf func(line string)) (LibraryChanges, error) {
	library, err := i.openedLibrary(key)
	if err != nil {
		return LibraryChanges{}, err
	}
	i.mu.Lock()
	hook := i.syncHook
	i.mu.Unlock()
	if hook == nil {
		return LibraryChanges{}, fmt.Errorf("%s registered no sync", i.manifest.Name)
	}
	var changes LibraryChanges
	for number := 0; ; number++ {
		if err := ctx.Err(); err != nil {
			return changes, err
		}
		result := make(chan stepResult, 2)
		go func() {
			var step stepResult
			step.err = i.runOnExecutor(func() error {
				library.changes = LibraryChanges{}
				value, err := hook(goja.Undefined(), i.vm.ToValue(map[string]any{"key": key, "step": number}))
				finished := stepResult{stored: library.changes, err: err}
				if err == nil {
					finished.err = decodeInto(value.Export(), &finished.answer)
				}
				result <- finished
				return nil
			})
			// The step may still be writing its results when the plugin stops under it
			if step.err != nil {
				result <- step
			}
		}()
		var step stepResult
		select {
		case step = <-result:
		case <-ctx.Done():
			return changes, ctx.Err()
		}
		changes.add(step.stored)
		if step.err != nil {
			return changes, step.err
		}
		answer := step.answer
		if answer.Message != "" {
			logf(answer.Message)
		}
		if answer.Done {
			return changes, nil
		}
		report(min(max(answer.Progress, 0), 99), answer.Item)
	}
}
