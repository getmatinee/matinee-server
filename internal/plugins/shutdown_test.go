// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests shutdown of scheduled callbacks, unfinished loads and blocked host calls

package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
)

func TestShutdownInterruptsScheduledWorkAndDiscardsQueuedJobs(t *testing.T) {
	db := dbtest.Open(t)
	m := testManager(t)
	m.deps.DB = db
	writePlugin(t, m, "scheduled", `{"id":"scheduled","name":"Scheduled","version":"1.0.0","scopes":["auth"]}`)
	script := `matinee.auth.registerProvider({name: 'Test', authenticate: function () { return null }})
	matinee.schedule(1, function () { started(); while (true) {} })`
	if err := os.WriteFile(filepath.Join(m.deps.Dir, "scheduled", "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Load("scheduled"); err != nil {
		t.Fatal(err)
	}
	inst := m.instances["scheduled"]
	started := make(chan struct{})
	if err := inst.runOnExecutor(func() error { return inst.vm.Set("started", func() { close(started) }) }); err != nil {
		t.Fatal(err)
	}
	inst.mu.Lock()
	inst.schedules[0].lastRun = time.Time{}
	inst.mu.Unlock()
	inst.runDueSchedules()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduled callback did not start")
	}
	ran := make(chan struct{}, 1)
	inst.jobs <- func() { ran <- struct{}{} }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inst.exited:
	default:
		t.Error("shutdown returned before the executor exited")
	}
	select {
	case <-ran:
		t.Error("queued work ran during shutdown")
	default:
	}
	if _, ok := PasswordAuthProvider(); ok {
		t.Error("provider survived shutdown")
	}
	if len(m.instances) != 0 {
		t.Error("instances survived shutdown")
	}
	if err := m.Load("scheduled"); !errors.Is(err, context.Canceled) {
		t.Errorf("load after shutdown = %v", err)
	}
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("repeated shutdown: %v", err)
	}
}

func TestShutdownCancelsPluginInitialization(t *testing.T) {
	db := dbtest.Open(t)
	m := testManager(t)
	m.deps.DB = db
	writePlugin(t, m, "loading", `{"id":"loading","name":"Loading","version":"1.0.0","scopes":["storage"]}`)
	if err := os.WriteFile(filepath.Join(m.deps.Dir, "loading", "main.js"), []byte(`matinee.storage.set('started', 'yes'); while (true) {}`), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded := make(chan error, 1)
	go func() { loaded <- m.Load("loading") }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var value string
		if err := db.QueryRowContext(ctx, `SELECT value FROM plugin_storage WHERE plugin_id = 'loading' AND key = 'started'`).Scan(&value); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("plugin did not enter initialization")
		case <-ticker.C:
		}
	}
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-loaded; err == nil {
		t.Error("cancelled initialization succeeded")
	}
	if len(m.instances) != 0 {
		t.Error("cancelled plugin was published")
	}
}

func TestShutdownRespectsDeadlineForBlockedHostCall(t *testing.T) {
	inst := loadAuthTestPlugin(t, "blocked-host", "")
	m := inst.manager
	m.instances[inst.manifest.ID] = inst
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	go func() {
		_ = inst.runOnExecutor(func() error { close(started); <-release; return nil })
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("blocked shutdown = %v, want deadline exceeded", err)
	}
}

func TestUnloadBoundsBlockedExecutorAndPreventsReplacement(t *testing.T) {
	inst := loadAuthTestPlugin(t, "blocked-unload", "")
	m := inst.manager
	m.instances[inst.manifest.ID] = inst
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-inst.exited
	})
	go func() { _ = inst.runOnExecutor(func() error { close(started); <-release; return nil }) }()
	<-started
	for _, operation := range []func() error{
		func() error { return m.Unload(inst.manifest.ID) },
		func() error { return m.Load(inst.manifest.ID) },
		func() error { return m.Remove(inst.manifest.ID) },
	} {
		result := make(chan error, 1)
		go func() { result <- operation() }()
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("blocked operation = %v", err)
			}
		case <-time.After(pluginStopTimeout + time.Second):
			t.Fatal("plugin operation did not return")
		}
		m.mu.RLock()
		retained := m.instances[inst.manifest.ID]
		m.mu.RUnlock()
		if retained != inst {
			t.Fatal("stopping instance lost its reservation")
		}
		if err := m.Unload("unrelated"); err != nil {
			t.Fatalf("unrelated operation blocked: %v", err)
		}
		call := make(chan error, 1)
		go func() {
			call <- inst.runOnExecutor(func() error { t.Error("stopped plugin ran a new job"); return nil })
		}()
		select {
		case err := <-call:
			if !errors.Is(err, ErrPluginNotRunning) {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("stopping plugin accepted a blocking call")
		}
	}
	close(release)
	<-inst.exited
	deadline := time.Now().Add(time.Second)
	for m.StatusFor(inst.manifest.ID).State != "disabled" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if m.StatusFor(inst.manifest.ID).State != "disabled" {
		t.Fatal("completed unload still reports running")
	}
}

// Lock wait and stop get separate budgets, or an unload right after a slow load is retired as hung with no time to exit
func TestUnloadQueuedBehindSlowLoadKeepsItsStopBudget(t *testing.T) {
	inst := loadAuthTestPlugin(t, "healthy", "")
	m := inst.manager
	m.deps.DB = dbtest.Open(t)
	m.instances[inst.manifest.ID] = inst
	writePlugin(t, m, "slow", `{"id":"slow","name":"Slow","version":"1.0.0"}`)
	hold := (pluginStopTimeout - 500*time.Millisecond).Milliseconds()
	script := fmt.Sprintf(`var end = Date.now() + %d; while (Date.now() < end) {}`, hold)
	if err := os.WriteFile(filepath.Join(m.deps.Dir, "slow", "main.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	go func() { _ = inst.runOnExecutor(func() error { close(started); <-release; return nil }) }()
	<-started

	loaded := make(chan error, 1)
	go func() { loaded <- m.Load("slow") }()
	deadline := time.Now().Add(time.Second)
	for len(m.operations) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(m.operations) == 0 {
		t.Fatal("slow load did not take the operation lock")
	}
	unloaded := make(chan error, 1)
	go func() { unloaded <- m.Unload(inst.manifest.ID) }()
	go func() {
		<-inst.ctx.Done()
		time.Sleep(time.Second)
		close(release)
	}()
	if err := <-loaded; err != nil {
		t.Fatalf("slow load: %v", err)
	}
	select {
	case err := <-unloaded:
		if err != nil {
			t.Fatalf("unload behind a slow load = %v, want the plugin stopped", err)
		}
	case <-time.After(2*pluginStopTimeout + time.Second):
		t.Fatal("unload did not return")
	}
	<-inst.exited
	if state := m.StatusFor(inst.manifest.ID).State; state != "disabled" {
		t.Errorf("state after unload = %q, want disabled", state)
	}
}
