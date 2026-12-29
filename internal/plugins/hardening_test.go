// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the limits a hostile or runaway plugin runs into, archive expansion, storage size and unload during a fetch

package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
)

// An endless run of zero bytes, which deflate packs into almost nothing
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func buildZip(t *testing.T, entries map[string]int64) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, size := range entries {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(f, zeroReader{}, size); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestExtractZipArchiveCapsEntriesAndExpandedSize(t *testing.T) {
	many := map[string]int64{}
	for n := 0; n <= pluginZipMaxEntries; n++ {
		many[fmt.Sprintf("f%d", n)] = 0
	}
	if err := extractZipArchive(buildZip(t, many), t.TempDir()); err == nil || !strings.Contains(err.Error(), "entries") {
		t.Errorf("an archive over the entry cap extracted: %v", err)
	}

	// Each part stays under the per-file cap, so only the running total can catch the pair
	half := int64(pluginZipMax/2 + 1)
	dest := t.TempDir()
	if err := extractZipArchive(buildZip(t, map[string]int64{"a.bin": half, "b.bin": half}), dest); err == nil || !strings.Contains(err.Error(), "expands") {
		t.Errorf("an archive expanding past the download cap extracted: %v", err)
	}

	dest = t.TempDir()
	if err := extractZipArchive(buildZip(t, map[string]int64{"manifest.json": 12, "main.js": 3000}), dest); err != nil {
		t.Fatalf("a small archive was refused: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dest, "main.js")); err != nil || info.Size() != 3000 {
		t.Errorf("main.js was not written whole: %v %v", info, err)
	}
}

func loadStoragePlugin(t *testing.T) *Instance {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte("matinee.log('ready')"), 0o644); err != nil {
		t.Fatal(err)
	}
	db := dbtest.Open(t)
	m := testManager(t)
	m.deps.DB = db
	manifest := Manifest{ID: "storage-test", Name: "Test", Version: "1.0.0", Main: "main.js", Scopes: []string{"storage"}}
	inst, err := newInstance(m, dir, manifest, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}
	t.Cleanup(func() {
		inst.close()
		_, _ = m.deps.DB.Exec(`DELETE FROM plugin_storage WHERE plugin_id = $1`, manifest.ID)
	})
	return inst
}

func storageSetJS(inst *Instance, key, value string) error {
	return inst.runOnExecutor(func() error {
		_, err := inst.vm.RunString(fmt.Sprintf("matinee.storage.set(%q, %q)", key, value))
		return err
	})
}

func TestStorageSetEnforcesSizeCapsAndQuota(t *testing.T) {
	inst := loadStoragePlugin(t)
	db := inst.manager.deps.DB

	if err := storageSetJS(inst, strings.Repeat("k", storageKeyMax+1), "v"); err == nil || !strings.Contains(err.Error(), "key exceeds") {
		t.Errorf("an oversized key was accepted: %v", err)
	}
	if err := storageSetJS(inst, "big", strings.Repeat("v", storageValueMax+1)); err == nil || !strings.Contains(err.Error(), "value exceeds") {
		t.Errorf("an oversized value was accepted: %v", err)
	}
	if err := storageSetJS(inst, "fits", strings.Repeat("v", storageValueMax)); err != nil {
		t.Errorf("a value at the cap was refused: %v", err)
	}

	// Fill the quota from the side, leaving room for one small write and nothing more
	filler := strings.Repeat("x", storageQuota-storageValueMax-len("fits")-len("room")-40)
	if _, err := db.Exec(`INSERT INTO plugin_storage (plugin_id, key, value) VALUES ($1, 'filler', $2)`, inst.manifest.ID, filler); err != nil {
		t.Fatal(err)
	}
	if err := storageSetJS(inst, "room", strings.Repeat("y", 30)); err != nil {
		t.Errorf("a write inside the quota was refused: %v", err)
	}
	if err := storageSetJS(inst, "over", strings.Repeat("z", 30)); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("a write past the quota was accepted: %v", err)
	}
	// Overwriting a key only counts its new size, so shrinking the filler must always work
	if err := storageSetJS(inst, "filler", "small"); err != nil {
		t.Errorf("overwriting the largest key was refused: %v", err)
	}
	if err := storageSetJS(inst, "over", strings.Repeat("z", 30)); err != nil {
		t.Errorf("the freed quota was not usable: %v", err)
	}

	var stored string
	if err := db.QueryRow(`SELECT value FROM plugin_storage WHERE plugin_id = $1 AND key = 'filler'`, inst.manifest.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if value, ok := inst.manager.open(stored); !ok || value != "small" {
		t.Errorf("filler = %q, want the overwritten value", value)
	}
}

func TestUnloadAbortsAnInFlightFetch(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			_, _ = w.Write([]byte("late"))
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte("matinee.log('ready')"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := testManager(t)
	inst, err := newInstance(m, dir, Manifest{ID: "fetch-test", Name: "Test", Version: "1.0.0", Main: "main.js", Scopes: []string{"network"}}, nil)
	if err != nil {
		t.Fatalf("plugin load failed: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := inst.hostFetch(srv.URL, nil)
		result <- err
	}()
	<-started
	inst.close()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the fetch ended with %v, want the cancelled context", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the fetch outlived the unload")
	}
}
