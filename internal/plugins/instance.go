// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Running plugin instance, its isolated goja runtime, executor loop and the matinee host object that is its whole capability surface

package plugins

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/go-ldap/ldap/v3"
)

const (
	jsCallTimeout     = 60 * time.Second
	httpFetchTimeout  = 30 * time.Second
	httpFetchBodyMax  = 10 << 20
	instanceQueueSize = 64
	logRingSize       = 200
)

// Sizes in the characters the database counts, and the quota covers one plugin's keys and values together
const (
	storageKeyMax   = 256
	storageValueMax = 64 << 10
	storageQuota    = 8 << 20
)

type scheduleEntry struct {
	everyMinutes int
	fn           goja.Callable
	lastRun      time.Time
}

// Timestamp is UTC and clients render it in the server timezone and hour format
type LogLine struct {
	Timestamp time.Time `json:"timestamp"`
	Line      string    `json:"line"`
}

type Instance struct {
	retireOnce sync.Once
	manager    *Manager
	dir        string
	manifest   Manifest
	config     map[string]any

	vm     *goja.Runtime
	jobs   chan func()
	exited chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.Mutex
	handlers     map[string][]goja.Callable
	httpHooks    map[string]goja.Callable
	callbackHook goja.Callable
	schedules    []*scheduleEntry
	logs         []LogLine
	state        string
	lastError    string
	providerIDs  []string
	scannerIDs   []string
	authProvider bool
	ldapConns    map[*ldap.Conn]struct{}
	libraries    map[string]*openLibrary
	syncHook     goja.Callable
}

func newInstance(m *Manager, dir string, manifest Manifest, config map[string]any) (*Instance, error) {
	ctx, cancel := context.WithCancel(m.ctx)
	inst := &Instance{
		manager:   m,
		dir:       dir,
		manifest:  manifest,
		config:    config,
		vm:        goja.New(),
		jobs:      make(chan func(), instanceQueueSize),
		exited:    make(chan struct{}),
		ctx:       ctx,
		cancel:    cancel,
		handlers:  map[string][]goja.Callable{},
		httpHooks: map[string]goja.Callable{},
		libraries: map[string]*openLibrary{},
		state:     "running",
	}
	inst.vm.SetFieldNameMapper(goja.UncapFieldNameMapper())
	// Plugins build OAuth state and PKCE verifiers from Math.random, so it draws from the system random source
	inst.vm.SetRandSource(cryptoFloat64)
	go inst.executorLoop()

	src, err := os.ReadFile(filepath.Join(dir, manifest.Main))
	if err != nil {
		inst.close()
		return nil, fmt.Errorf("plugin entrypoint %s not readable: %w", manifest.Main, err)
	}

	if err := inst.runOnExecutor(func() error {
		if err := inst.installHostAPI(); err != nil {
			return err
		}
		_, err := inst.vm.RunScript(manifest.Main, string(src))
		return err
	}); err != nil {
		inst.close()
		return nil, fmt.Errorf("plugin init failed: %w", err)
	}
	return inst, nil
}

func (i *Instance) executorLoop() {
	defer close(i.exited)
	defer i.unregisterExtensions()
	defer i.closeLDAPConns()
	defer i.closeLibraries()
	stopInterrupt := context.AfterFunc(i.ctx, func() {
		i.vm.Interrupt("plugin stopped")
		i.closeLDAPConns()
	})
	defer stopInterrupt()
	for i.ctx.Err() == nil {
		select {
		case job := <-i.jobs:
			if i.ctx.Err() != nil {
				return
			}
			job()
		case <-i.ctx.Done():
			return
		}
	}
}

// Recovers a panic in body and hands it to onPanic, which may be nil
func (i *Instance) guarded(interruptMsg string, body func(), onPanic func(r any)) {
	if i.ctx.Err() != nil {
		return
	}
	// Clearing the interrupt has to come after the timer is stopped, or a late fire leaks into the next job
	defer func() {
		i.vm.ClearInterrupt()
		if r := recover(); r != nil && onPanic != nil {
			onPanic(r)
		}
	}()
	timer := time.AfterFunc(jsCallTimeout, func() {
		i.vm.Interrupt(interruptMsg)
	})
	defer timer.Stop()
	body()
}

func (i *Instance) runOnExecutor(fn func() error) error {
	if i.ctx.Err() != nil {
		return ErrPluginNotRunning
	}
	errCh := make(chan error, 1)
	job := func() {
		i.guarded("plugin call timed out", func() {
			errCh <- fn()
		}, func(r any) {
			errCh <- fmt.Errorf("plugin panicked: %v", r)
		})
	}
	select {
	case i.jobs <- job:
	case <-i.ctx.Done():
		return ErrPluginNotRunning
	}
	select {
	case err := <-errCh:
		return err
	case <-i.ctx.Done():
		return ErrPluginNotRunning
	case <-i.exited:
		return ErrPluginNotRunning
	}
}

func (i *Instance) dispatchEvent(event string, payload map[string]any) {
	if i.ctx.Err() != nil {
		return
	}
	i.mu.Lock()
	handlers := append([]goja.Callable(nil), i.handlers[event]...)
	i.mu.Unlock()
	if len(handlers) == 0 {
		return
	}
	job := func() {
		i.guarded("event handler timed out", func() {
			value := i.vm.ToValue(payload)
			for _, handler := range handlers {
				if _, err := handler(goja.Undefined(), value); err != nil {
					i.appendLog("error", fmt.Sprintf("event %s handler error: %v", event, err))
				}
			}
		}, func(r any) {
			i.appendLog("error", fmt.Sprintf("event %s handler panicked: %v", event, r))
		})
	}
	select {
	case i.jobs <- job:
	default:
		i.appendLog("error", fmt.Sprintf("event %s dropped: plugin queue full", event))
	}
}

func (i *Instance) runDueSchedules() {
	if i.ctx.Err() != nil {
		return
	}
	now := time.Now()
	i.mu.Lock()
	var due []*scheduleEntry
	for _, entry := range i.schedules {
		if now.Sub(entry.lastRun) >= time.Duration(entry.everyMinutes)*time.Minute {
			entry.lastRun = now
			due = append(due, entry)
		}
	}
	i.mu.Unlock()
	for _, entry := range due {
		fn := entry.fn
		job := func() {
			i.guarded("scheduled task timed out", func() {
				if _, err := fn(goja.Undefined(), goja.Undefined()); err != nil {
					i.appendLog("error", fmt.Sprintf("scheduled task error: %v", err))
				}
			}, func(r any) {
				i.appendLog("error", fmt.Sprintf("scheduled task panicked: %v", r))
			})
		}
		select {
		case i.jobs <- job:
		default:
			i.appendLog("error", "scheduled task dropped: plugin queue full")
		}
	}
}

func (i *Instance) close() {
	i.cancel()
	<-i.exited
}

func (i *Instance) setState(state, lastError string) {
	i.mu.Lock()
	i.state = state
	i.lastError = lastError
	i.mu.Unlock()
}

func (i *Instance) status() Status {
	i.mu.Lock()
	defer i.mu.Unlock()
	return Status{PluginID: i.manifest.ID, State: i.state, LastError: i.lastError}
}

func (i *Instance) appendLog(level, line string) {
	if level == "debug" && !i.manager.debugEnabled() {
		return
	}
	entry := LogLine{Timestamp: time.Now().UTC(), Line: line}
	i.mu.Lock()
	i.logs = append(i.logs, entry)
	if len(i.logs) > logRingSize {
		i.logs = i.logs[len(i.logs)-logRingSize:]
	}
	i.mu.Unlock()
	logbuffer.Logf(level, "plugin", "plugin[%s]: %s", i.manifest.ID, line)
}

func joinLogArgs(call goja.FunctionCall) string {
	parts := make([]string, 0, len(call.Arguments))
	for _, arg := range call.Arguments {
		parts = append(parts, arg.String())
	}
	return strings.Join(parts, " ")
}

func (i *Instance) logLines() []LogLine {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]LogLine(nil), i.logs...)
}

func (i *Instance) installHostAPI() error {
	host := i.vm.NewObject()

	manifest, err := jsonObject(i.manifest)
	if err != nil {
		return err
	}
	_ = host.Set("manifest", manifest)
	_ = host.Set("version", 1)

	_ = host.Set("log", func(call goja.FunctionCall) goja.Value {
		i.appendLog("info", joinLogArgs(call))
		return goja.Undefined()
	})

	_ = host.Set("debug", func(call goja.FunctionCall) goja.Value {
		i.appendLog("debug", joinLogArgs(call))
		return goja.Undefined()
	})

	_ = host.Set("activity", func(def map[string]any) {
		key := mapStr(def, "key")
		if key == "" {
			return
		}
		if done, _ := def["done"].(bool); done {
			i.manager.clearActivity(i.manifest.ID, key)
			if message := mapStr(def, "message"); message != "" {
				logbuffer.AlertCoded("info", "plugin", i.manifest.Name+": "+message, "", nil)
			}
			return
		}
		act := Activity{
			PluginID:   i.manifest.ID,
			PluginName: i.manifest.Name,
			Key:        key,
			Title:      mapStr(def, "title"),
			UpdatedAt:  time.Now(),
		}
		switch v := def["progress"].(type) {
		case int64:
			p := int(v)
			act.Progress = &p
		case float64:
			p := int(v)
			act.Progress = &p
		}
		i.manager.setActivity(act)
	})

	_ = host.Set("getConfig", func() map[string]any {
		i.mu.Lock()
		defer i.mu.Unlock()
		out := map[string]any{}
		maps.Copy(out, i.config)
		return out
	})

	_ = host.Set("on", func(event string, handler goja.Callable) {
		i.mu.Lock()
		i.handlers[event] = append(i.handlers[event], handler)
		i.mu.Unlock()
	})

	_ = host.Set("schedule", func(everyMinutes int, fn goja.Callable) {
		if everyMinutes < 1 {
			everyMinutes = 1
		}
		i.mu.Lock()
		i.schedules = append(i.schedules, &scheduleEntry{everyMinutes: everyMinutes, fn: fn, lastRun: time.Now()})
		i.mu.Unlock()
	})

	if i.manifest.HasScope("storage") {
		i.installStorageAPI(host)
	}
	httpObj := i.vm.NewObject()
	_ = httpObj.Set("fetch", i.hostFetch)
	_ = httpObj.Set("onRequest", func(name string, fn goja.Callable) {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			panic(i.vm.ToValue("http.onRequest: name required"))
		}
		i.mu.Lock()
		i.httpHooks[name] = fn
		i.mu.Unlock()
	})
	_ = httpObj.Set("onCallback", func(fn goja.Callable) {
		i.mu.Lock()
		i.callbackHook = fn
		i.mu.Unlock()
	})
	_ = host.Set("http", httpObj)

	i.installCryptoAPI(host)
	i.installExtensionAPI(host)
	i.installPlaylistAPI(host)
	i.installWatchStateAPI(host)
	i.installAuthAPI(host)
	i.installLDAPAPI(host)
	i.installLibraryAPI(host)

	return i.vm.Set("matinee", host)
}

// Plain objects under the JSON names, since the field mapper would turn ID into iD
func jsonObject(value any) (map[string]any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = json.Unmarshal(raw, &out)
	return out, err
}

func (i *Instance) installStorageAPI(host *goja.Object) {
	storage := i.vm.NewObject()
	_ = storage.Set("get", func(key string) goja.Value {
		var value sql.NullString
		err := i.manager.deps.DB.QueryRow(
			`SELECT value FROM plugin_storage WHERE plugin_id = $1 AND key = $2`,
			i.manifest.ID, key,
		).Scan(&value)
		if err != nil || !value.Valid {
			return goja.Null()
		}
		plain, ok := i.manager.open(value.String)
		if !ok {
			return goja.Null()
		}
		return i.vm.ToValue(plain)
	})
	_ = storage.Set("set", func(key, value string) {
		if err := i.storageSet(key, value); err != nil {
			panic(i.vm.ToValue("storage.set: " + err.Error()))
		}
	})
	_ = storage.Set("delete", func(key string) {
		_, _ = i.manager.deps.DB.Exec(`DELETE FROM plugin_storage WHERE plugin_id = $1 AND key = $2`, i.manifest.ID, key)
	})
	_ = host.Set("storage", storage)
}

// Quota check and write are not atomic, which is fine because one plugin's calls all run on its executor goroutine
func (i *Instance) storageSet(key, value string) error {
	if len(key) > storageKeyMax {
		return fmt.Errorf("key exceeds %d bytes", storageKeyMax)
	}
	if len(value) > storageValueMax {
		return fmt.Errorf("value exceeds %d KiB", storageValueMax>>10)
	}
	var used int64
	if err := i.manager.deps.DB.QueryRow(`
		SELECT COALESCE(SUM(LENGTH(key) + `+plainLengthSQL+`), 0) FROM plugin_storage
		WHERE plugin_id = $1 AND key <> $2
	`, i.manifest.ID, key).Scan(&used); err != nil {
		return err
	}
	if used+int64(len(key)+len(value)) > storageQuota {
		return fmt.Errorf("plugin storage quota of %d MiB exhausted", storageQuota>>20)
	}
	sealed, err := i.manager.seal(value)
	if err != nil {
		return err
	}
	_, err = i.manager.deps.DB.Exec(`
		INSERT INTO plugin_storage (plugin_id, key, value, updated_at) VALUES ($1, $2, $3, NOW())
		ON CONFLICT (plugin_id, key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()
	`, i.manifest.ID, key, sealed)
	return err
}

type fetchOptions struct {
	Method   string            `json:"method"`
	Headers  map[string]string `json:"headers"`
	Body     string            `json:"body"`
	Insecure bool              `json:"insecure"`
}

type fetchResult struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// Addresses can carry a key in their query, so errors and log lines name them without it
func (i *Instance) hostFetch(address string, opts *fetchOptions) (*fetchResult, error) {
	if !i.manifest.HasScope("network") {
		return nil, fmt.Errorf("plugin does not declare the \"network\" scope")
	}
	if !strings.HasPrefix(address, "http://") && !strings.HasPrefix(address, "https://") {
		return nil, fmt.Errorf("only http(s) URLs are allowed")
	}
	method := http.MethodGet
	var body io.Reader
	headers := map[string]string{}
	client := guardedFetchClient
	if opts != nil {
		if opts.Method != "" {
			method = strings.ToUpper(opts.Method)
		}
		if opts.Body != "" {
			body = strings.NewReader(opts.Body)
		}
		headers = opts.Headers
		if opts.Insecure {
			client = guardedInsecureFetchClient
		}
	}
	req, err := http.NewRequestWithContext(i.ctx, method, address, body)
	if err != nil {
		return nil, errors.New("invalid URL")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Matinee-Plugin/"+i.manifest.ID)
	}
	logURL := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		i.appendLog("debug", fmt.Sprintf("fetch %s %s failed after %dms: %v", method, logURL, time.Since(start).Milliseconds(), err))
		return nil, fmt.Errorf("%s %s: %w", method, logURL, err)
	}
	defer resp.Body.Close()
	i.appendLog("debug", fmt.Sprintf("fetch %s %s -> %d (%dms)", method, logURL, resp.StatusCode, time.Since(start).Milliseconds()))
	data, err := io.ReadAll(io.LimitReader(resp.Body, httpFetchBodyMax))
	if err != nil {
		return nil, err
	}
	respHeaders := map[string]string{}
	for k := range resp.Header {
		respHeaders[strings.ToLower(k)] = resp.Header.Get(k)
	}
	return &fetchResult{Status: resp.StatusCode, Headers: respHeaders, Body: string(data)}, nil
}

// Uniform from zero up to but excluding one, built from the 53 bits a float64 mantissa holds
func cryptoFloat64() float64 {
	var b [8]byte
	_, _ = crand.Read(b[:])
	return float64(binary.BigEndian.Uint64(b[:])>>11) / (1 << 53)
}
