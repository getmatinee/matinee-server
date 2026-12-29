// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests how a plugin and the scan job of its library work together, and what the libraries API refuses

package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/google/uuid"
)

type recordingStore struct {
	mu     sync.Mutex
	stored []string
	kept   []string
}

func (s *recordingStore) OpenPluginLibrary(context.Context, string, LibrarySpec) (uuid.UUID, bool, error) {
	return uuid.New(), true, nil
}

func (s *recordingStore) StorePluginEpisodes(_ context.Context, _ uuid.UUID, source string, batch LibraryBatch) (LibraryChanges, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, episode := range batch.Episodes {
		s.stored = append(s.stored, source+" "+batch.Series.ID+" "+episode.ID)
	}
	return LibraryChanges{Added: len(batch.Episodes)}, nil
}

func (s *recordingStore) PrunePluginEpisodes(_ context.Context, _ uuid.UUID, keep []string) (LibraryChanges, error) {
	s.kept = keep
	return LibraryChanges{Removed: 1}, nil
}

func (s *recordingStore) PluginEpisodeFiles(context.Context, uuid.UUID) (map[string]string, error) {
	return map[string]string{"aaa": "file-of-aaa"}, nil
}

func (s *recordingStore) RequestPluginSync(context.Context, uuid.UUID, bool) (bool, error) {
	return true, nil
}

const openTube = `matinee.libraries.open({ key: 'home', name: 'Videos', baseUrl: 'http://tube.example', headers: { Authorization: 'Token right' } });`

func libraryManager(t *testing.T) (*Manager, *recordingStore) {
	t.Helper()
	m := testManager(t)
	store := &recordingStore{}
	m.deps.Libraries = store
	m.deps.MediaFolder = func(folder string) (string, bool, error) {
		if strings.Contains(folder, "..") {
			return "", false, errors.New("outside")
		}
		return folder, folder != "", nil
	}
	return m, store
}

func publish(m *Manager, inst *Instance) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instances[inst.manifest.ID] = inst
}

var tubeManifest = Manifest{ID: "tube", Name: "Tube", Scopes: []string{"libraries"}}

func TestAScanRunsTheSyncOfThePluginStepByStep(t *testing.T) {
	m, store := libraryManager(t)
	publish(m, startPlugin(t, m, tubeManifest, openTube+`
		matinee.libraries.onSync(function (run) {
			if (run.step < 2) {
				matinee.libraries.put(run.key, { series: { id: 'one', title: 'One' }, episodes: [{ id: 'v' + run.step, date: '2024-01-0' + (run.step + 1) }] });
				return { progress: run.step * 50, item: 'One', message: 'step ' + run.step };
			}
			matinee.libraries.prune(run.key, ['v0', 'v1']);
			return { done: true };
		});`))
	var progress []int
	var lines []string
	changes, err := m.SyncLibrary(context.Background(), "tube", "home", func(percent int, _ string) { progress = append(progress, percent) }, func(line string) { lines = append(lines, line) })
	if err != nil || changes != (LibraryChanges{Added: 2, Removed: 1}) {
		t.Fatalf("changes %+v, err %v", changes, err)
	}
	if strings.Join(store.stored, ",") != "tube/home one v0,tube/home one v1" || len(store.kept) != 2 {
		t.Errorf("stored %v, kept %v", store.stored, store.kept)
	}
	if len(progress) != 2 || progress[1] != 50 || strings.Join(lines, ",") != "step 0,step 1" {
		t.Errorf("progress %v, log %v", progress, lines)
	}
}

func TestACancelledScanStopsBetweenTwoSteps(t *testing.T) {
	m, store := libraryManager(t)
	publish(m, startPlugin(t, m, tubeManifest, openTube+`
		matinee.libraries.onSync(function (run) {
			matinee.libraries.put(run.key, { series: { id: 'one', title: 'One' }, episodes: [{ id: 'v' + run.step }] });
			return {};
		});`))
	ctx, cancel := context.WithCancel(context.Background())
	_, err := m.SyncLibrary(ctx, "tube", "home", func(int, string) {
		if len(store.stored) == 3 {
			cancel()
		}
	}, func(string) {})
	// Gives a step that was started all the same the time to store its episode
	time.Sleep(50 * time.Millisecond)
	inst, _ := m.instance("tube")
	if idle := inst.runOnExecutor(func() error { return nil }); idle != nil {
		t.Fatal(idle)
	}
	if !errors.Is(err, context.Canceled) || len(store.stored) != 3 {
		t.Errorf("%d steps ran, err %v", len(store.stored), err)
	}
}

func TestACancelledScanDoesNotWaitForASlowStep(t *testing.T) {
	m, _ := libraryManager(t)
	inst := startPlugin(t, m, tubeManifest, openTube+`matinee.libraries.onSync(function () { var end = Date.now() + 1500; while (Date.now() < end) {} return {}; });`)
	publish(m, inst)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := m.SyncLibrary(ctx, "tube", "home", func(int, string) {}, func(string) {})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Errorf("the scan ended after %s with %v", time.Since(start), err)
	}
}

func TestSavingTheSettingsStartsTheSyncOver(t *testing.T) {
	m, _ := libraryManager(t)
	script := openTube + `matinee.libraries.onSync(function (run) { return { done: run.step === 2 }; });`
	first := startPlugin(t, m, tubeManifest, script)
	publish(m, first)
	var once sync.Once
	restarted := 0
	_, err := m.SyncLibrary(context.Background(), "tube", "home", func(int, string) {
		once.Do(func() {
			first.close()
			go func() {
				time.Sleep(50 * time.Millisecond)
				publish(m, startPlugin(t, m, tubeManifest, script))
			}()
		})
	}, func(string) { restarted++ })
	if err != nil || restarted != 1 {
		t.Errorf("restarted %d times, err %v", restarted, err)
	}
}

func TestAScanWithoutItsPluginSaysSo(t *testing.T) {
	m, _ := libraryManager(t)
	wait := syncRestartWait
	syncRestartWait = 10 * time.Millisecond
	defer func() { syncRestartWait = wait }()
	quiet := func(string) {}
	if _, err := m.SyncLibrary(context.Background(), "tube", "home", nil, quiet); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("a stopped plugin answered %v", err)
	}
	publish(m, startPlugin(t, m, tubeManifest, `matinee.log('no server yet')`))
	if _, err := m.SyncLibrary(context.Background(), "tube", "home", nil, quiet); err == nil || !strings.Contains(err.Error(), "no longer lists") {
		t.Errorf("a plugin without the server answered %v", err)
	}
}

func TestStoppingThePluginForgetsTheToken(t *testing.T) {
	m, _ := libraryManager(t)
	inst := startPlugin(t, m, tubeManifest, openTube)
	publish(m, inst)
	source, ok := remotemedia.SourceNamed("tube/home")
	if !ok || source.Headers["Authorization"] != "Token right" || !m.FillsLibrary("tube", "home") {
		t.Fatalf("source %+v is not registered", source)
	}
	inst.close()
	if _, ok := remotemedia.SourceNamed("tube/home"); ok || m.FillsLibrary("tube", "home") {
		t.Error("the source outlived its plugin")
	}
}

func TestTheLibrariesAPIRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		"an empty list to keep":        {openTube + `matinee.libraries.prune('home', []);`, "prune needs"},
		"a series id that is a path":   {openTube + `matinee.libraries.put('home', { series: { id: '../x', title: 'X' }, episodes: [] });`, "invalid series id"},
		"an episode id that is a path": {openTube + `matinee.libraries.put('home', { series: { id: 'x', title: 'X' }, episodes: [{ id: 'a/b' }] });`, "invalid episode id"},
		"a broken date":                {openTube + `matinee.libraries.put('home', { series: { id: 'x', title: 'X' }, episodes: [{ id: 'a', date: 'May' }] });`, "invalid date"},
		"a library it did not open":    {`matinee.libraries.put('other', { series: { id: 'x', title: 'X' }, episodes: [] });`, "is not open"},
		"an address without a scheme":  {`matinee.libraries.open({ key: 'home', name: 'Videos', baseUrl: 'file:///etc' });`, "http(s)"},
		"a library without a name":     {`matinee.libraries.open({ key: 'home', name: ' ', baseUrl: 'http://tube.example' });`, "needs a name"},
		"a folder outside":             {`matinee.libraries.open({ key: 'home', name: 'Videos', baseUrl: 'http://tube.example', folder: '../etc' });`, "outside"},
	} {
		t.Run(name, func(t *testing.T) {
			m, store := libraryManager(t)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(tc.script), 0o644); err != nil {
				t.Fatal(err)
			}
			manifest := tubeManifest
			manifest.Main = "main.js"
			inst, err := newInstance(m, dir, manifest, nil)
			if err == nil {
				inst.close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(store.stored) > 0 {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOnlyTheScopeOpensTheLibrariesAPI(t *testing.T) {
	m, _ := libraryManager(t)
	inst := startPlugin(t, m, Manifest{ID: "nosy", Name: "Nosy", Scopes: []string{"network"}}, `matinee.log(typeof matinee.libraries)`)
	if logs := inst.logLines(); len(logs) != 1 || logs[0].Line != "undefined" {
		t.Errorf("the plugin saw %v", logs)
	}
}
