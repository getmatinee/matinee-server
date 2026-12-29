// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package plugins hosts JavaScript plugins, each in its own goja runtime and executor goroutine, with the `matinee` host object as its whole world
package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/product"
	"github.com/google/uuid"
)

type Manifest struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Version     string        `json:"version"`
	Description string        `json:"description,omitempty"`
	Author      string        `json:"author,omitempty"`
	Homepage    string        `json:"homepage,omitempty"`
	Icon        string        `json:"icon,omitempty"`
	IconURL     string        `json:"icon_url,omitempty"`
	Main        string        `json:"main,omitempty"`
	Scopes      []string      `json:"scopes,omitempty"`
	Config      []ConfigField `json:"config,omitempty"`
	MatineeMin  string        `json:"matinee_min,omitempty"`
}

// Plugins asking for any other scope need a newer server
var knownScopes = []string{"storage", "network", "playlists", "watch-states", "libraries", "metadata-providers", "scanners", "auth", "ldap"}

// The first scope in scopes this server does not know, or "" when it knows them all
func UnknownScope(scopes []string) string {
	for _, scope := range scopes {
		if !slices.Contains(knownScopes, scope) {
			return scope
		}
	}
	return ""
}

func (m Manifest) HasScope(scope string) bool {
	return slices.Contains(m.Scopes, scope)
}

// Fields, AddLabel, RemoveHook and RemoveConfirm belong to the type list, whose value is an array of objects with an id each. Collapsed belongs to the type section, which holds no value
type ConfigField struct {
	Key           string        `json:"key"`
	Label         string        `json:"label"`
	Type          string        `json:"type,omitempty"`
	Required      bool          `json:"required,omitempty"`
	Description   string        `json:"description,omitempty"`
	Placeholder   string        `json:"placeholder,omitempty"`
	Action        string        `json:"action,omitempty"`
	OptionsHook   string        `json:"options_hook,omitempty"`
	StatusHook    string        `json:"status_hook,omitempty"`
	Fields        []ConfigField `json:"fields,omitempty"`
	AddLabel      string        `json:"add_label,omitempty"`
	RemoveHook    string        `json:"remove_hook,omitempty"`
	RemoveConfirm string        `json:"remove_confirm,omitempty"`
	Collapsed     bool          `json:"collapsed,omitempty"`
}

// MediaFolder resolves a folder below the media root. What Libraries needs may be nil without it
type Deps struct {
	DB              *sql.DB
	Dir             string
	Secret          string
	Debug           func() bool
	ActivityChanged func()
	WatchChanged    func(userID uuid.UUID)
	Libraries       LibraryStore
	RemoveLibrary   func(id uuid.UUID) error
	MediaFolder     func(folder string) (full string, found bool, err error)
}

type Activity struct {
	PluginID   string    `json:"plugin_id"`
	PluginName string    `json:"plugin_name"`
	Key        string    `json:"key"`
	Title      string    `json:"title"`
	Progress   *int      `json:"progress,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

const activityMaxAge = 5 * time.Minute
const pluginStopTimeout = 2 * time.Second

type Status struct {
	PluginID  string `json:"plugin_id"`
	State     string `json:"state"`
	LastError string `json:"last_error,omitempty"`
}

type Manager struct {
	deps Deps

	mu         sync.RWMutex
	instances  map[string]*Instance
	loadErrors map[string]string

	activityMu sync.Mutex
	activities map[string]Activity

	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	operations chan struct{}
}

func NewManager(deps Deps) *Manager {
	if err := os.MkdirAll(deps.Dir, 0o755); err != nil {
		log.Printf("plugins: cannot create plugin directory %s: %v", deps.Dir, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		deps:       deps,
		instances:  map[string]*Instance{},
		activities: map[string]Activity{},
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		operations: make(chan struct{}, 1),
	}
	go m.schedulerLoop()
	return m
}

func (m *Manager) debugEnabled() bool {
	return m.deps.Debug != nil && m.deps.Debug()
}

func (m *Manager) logDebug(format string, args ...any) {
	if !m.debugEnabled() {
		return
	}
	log.Printf("[DEBUG] "+format, args...)
}

func (m *Manager) LoadInstalled() {
	rows, err := m.deps.DB.Query(`SELECT plugin_id FROM plugins WHERE enabled`)
	if err != nil {
		log.Printf("plugins: failed to list installed plugins: %v", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			m.logDebug("plugins: skipped a row that failed to scan: %v", err)
			continue
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		log.Printf("plugins: failed to list installed plugins: %v", err)
	}
	for _, id := range ids {
		if err := m.Load(id); err != nil {
			log.Printf("plugins: failed to load %s: %v", id, err)
		}
	}
}

func (m *Manager) Load(pluginID string) error {
	lockCtx, cancelLock := context.WithTimeout(m.ctx, pluginStopTimeout)
	err := m.lockOperation(lockCtx)
	cancelLock()
	if err != nil {
		return err
	}
	defer func() { <-m.operations }()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	// The stop gets its own budget, or a long wait for the slot would leave it none
	stopCtx, cancelStop := context.WithTimeout(m.ctx, pluginStopTimeout)
	defer cancelStop()
	if err := m.stopInstance(stopCtx, pluginID); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.loadErrors, pluginID)
	m.mu.Unlock()

	dir := filepath.Join(m.deps.Dir, pluginID)
	manifest, err := ReadManifest(dir)
	if err != nil {
		return err
	}
	if manifest.MatineeMin != "" && CompareVersions(product.Version, manifest.MatineeMin) < 0 {
		err := fmt.Errorf("plugin requires Matinee %s or newer (server is %s)", manifest.MatineeMin, product.Version)
		m.recordState(pluginID, "error", err.Error())
		return err
	}
	// The installed directory is the source of truth, so manifest edits made outside an install reach the row here
	if m.deps.DB != nil {
		if manifestJSON, err := json.Marshal(manifest); err == nil {
			_, _ = m.deps.DB.Exec(
				`UPDATE plugins SET manifest = $1, version = $2, name = $3, updated_at = NOW() WHERE plugin_id = $4`,
				string(manifestJSON), manifest.Version, manifest.Name, pluginID,
			)
		}
	}

	var configJSON []byte
	_ = m.deps.DB.QueryRow(`SELECT config FROM plugins WHERE plugin_id = $1`, pluginID).Scan(&configJSON)
	m.sealStored(pluginID, manifest.Config, configJSON)

	inst, err := newInstance(m, dir, manifest, m.OpenConfig(manifest.Config, configJSON))
	if err != nil {
		m.recordState(pluginID, "error", err.Error())
		return err
	}

	if err := m.ctx.Err(); err != nil {
		inst.close()
		return err
	}
	m.mu.Lock()
	m.instances[pluginID] = inst
	m.mu.Unlock()
	m.recordState(pluginID, "running", "")
	return nil
}

func (m *Manager) lockOperation(ctx context.Context) error {
	select {
	case m.operations <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) Unload(pluginID string) error {
	lockCtx, cancelLock := context.WithTimeout(m.ctx, pluginStopTimeout)
	err := m.lockOperation(lockCtx)
	cancelLock()
	if err != nil {
		return err
	}
	defer func() { <-m.operations }()
	stopCtx, cancelStop := context.WithTimeout(m.ctx, pluginStopTimeout)
	defer cancelStop()
	return m.stopInstance(stopCtx, pluginID)
}

func (m *Manager) stopInstance(ctx context.Context, pluginID string) error {
	m.mu.RLock()
	inst, ok := m.instances[pluginID]
	m.mu.RUnlock()
	if ok {
		inst.cancel()
		select {
		case <-inst.exited:
		case <-ctx.Done():
			inst.setState("error", "Plugin is still stopping")
			inst.retireOnce.Do(func() {
				go func() {
					select {
					case <-inst.exited:
					case <-m.ctx.Done():
						return
					}
					if err := m.lockOperation(m.ctx); err != nil {
						return
					}
					defer func() { <-m.operations }()
					m.mu.RLock()
					current := m.instances[pluginID] == inst
					m.mu.RUnlock()
					if current {
						_ = m.stopInstance(m.ctx, pluginID)
					}
				}()
			})
			return ctx.Err()
		}
		m.mu.Lock()
		delete(m.instances, pluginID)
		m.mu.Unlock()
	}
	m.activityMu.Lock()
	for key, act := range m.activities {
		if act.PluginID == pluginID {
			delete(m.activities, key)
		}
	}
	m.activityMu.Unlock()
	return nil
}

func (m *Manager) setActivity(act Activity) {
	m.activityMu.Lock()
	m.activities[act.PluginID+"/"+act.Key] = act
	m.activityMu.Unlock()
	if m.deps.ActivityChanged != nil {
		m.deps.ActivityChanged()
	}
}

func (m *Manager) clearActivity(pluginID, key string) {
	m.activityMu.Lock()
	delete(m.activities, pluginID+"/"+key)
	m.activityMu.Unlock()
	if m.deps.ActivityChanged != nil {
		m.deps.ActivityChanged()
	}
}

// Drops entries a plugin stopped refreshing because it crashed or is stuck mid-run
func (m *Manager) Activities() []Activity {
	m.activityMu.Lock()
	defer m.activityMu.Unlock()
	out := []Activity{}
	for key, act := range m.activities {
		if time.Since(act.UpdatedAt) > activityMaxAge {
			delete(m.activities, key)
			continue
		}
		out = append(out, act)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PluginID != out[j].PluginID {
			return out[i].PluginID < out[j].PluginID
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (m *Manager) recordState(pluginID, state, lastError string) {
	m.mu.Lock()
	if inst, ok := m.instances[pluginID]; ok {
		inst.setState(state, lastError)
	} else if state == "error" {
		// Load unloads before it starts, so a failure here has no instance to write to
		if m.loadErrors == nil {
			m.loadErrors = map[string]string{}
		}
		m.loadErrors[pluginID] = lastError
	}
	m.mu.Unlock()
}

func (m *Manager) StatusFor(pluginID string) Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if inst, ok := m.instances[pluginID]; ok {
		return inst.status()
	}
	if reason, ok := m.loadErrors[pluginID]; ok {
		return Status{PluginID: pluginID, State: "error", LastError: reason}
	}
	return Status{PluginID: pluginID, State: "disabled"}
}

func (m *Manager) Logs(pluginID string) []LogLine {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if inst, ok := m.instances[pluginID]; ok {
		return inst.logLines()
	}
	return nil
}

func (m *Manager) Emit(event string, payload map[string]any) {
	m.mu.RLock()
	targets := make([]*Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		targets = append(targets, inst)
	}
	m.mu.RUnlock()
	// The runtimes read their event at different times and may write to it, so none shares it with another
	for _, inst := range targets {
		inst.dispatchEvent(event, maps.Clone(payload))
	}
}

func (m *Manager) Shutdown(ctx context.Context) error {
	m.cancel()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) schedulerLoop() {
	defer close(m.done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.mu.RLock()
			targets := make([]*Instance, 0, len(m.instances))
			for _, inst := range m.instances {
				targets = append(targets, inst)
			}
			m.mu.RUnlock()
			for _, inst := range targets {
				inst.runDueSchedules()
			}
		case <-m.ctx.Done():
			m.operations <- struct{}{}
			m.mu.Lock()
			instances := m.instances
			m.instances = map[string]*Instance{}
			m.mu.Unlock()
			for _, inst := range instances {
				inst.close()
			}
			<-m.operations
			m.activityMu.Lock()
			clear(m.activities)
			m.activityMu.Unlock()
			return
		}
	}
}

func ReadManifest(dir string) (Manifest, error) {
	var manifest Manifest
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return manifest, fmt.Errorf("manifest.json not readable: %w", err)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, fmt.Errorf("manifest.json invalid: %w", err)
	}
	if manifest.ID == "" || manifest.Name == "" || manifest.Version == "" {
		return manifest, fmt.Errorf("manifest.json must set id, name and version")
	}
	if !validPluginID(manifest.ID) {
		return manifest, fmt.Errorf("manifest.json id %q is not lowercase kebab-case", manifest.ID)
	}
	if scope := UnknownScope(manifest.Scopes); scope != "" {
		return manifest, fmt.Errorf("manifest.json asks for scope %q, which this server does not know", scope)
	}
	if manifest.Main == "" {
		manifest.Main = "main.js"
	}
	return manifest, nil
}
