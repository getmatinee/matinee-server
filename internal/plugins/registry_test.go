// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for registry fetching, reference resolution and plugin installs

package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

const mainRegistry = "https://raw.githubusercontent.com/getmatinee/matinee-plugins/main/registry.json"

// Builds a Manager without a database or scheduler. Install touches neither
func testManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(Deps{Dir: t.TempDir(), Secret: "a-secret-only-these-tests-use-0123"})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Errorf("plugin shutdown: %v", err)
		}
	})
	return m
}

func tlsRegistry(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	guarded := registryTransport
	registryTransport = srv.Client().Transport
	t.Cleanup(func() {
		registryTransport = guarded
		srv.Close()
	})
	return srv
}

func TestResolveRegistryRefResolvesAgainstTheBranchItWasFetchedFrom(t *testing.T) {
	const devRegistry = "https://raw.githubusercontent.com/getmatinee/matinee-plugins/dev/registry.json"

	main, err := resolveRegistryRef(mainRegistry, ensureTrailingSlash("plugins/hello-world"))
	if err != nil {
		t.Fatal(err)
	}
	want := "https://raw.githubusercontent.com/getmatinee/matinee-plugins/main/plugins/hello-world/"
	if main != want {
		t.Errorf("main branch: got %q, want %q", main, want)
	}

	dev, err := resolveRegistryRef(devRegistry, ensureTrailingSlash("plugins/hello-world"))
	if err != nil {
		t.Fatal(err)
	}
	want = "https://raw.githubusercontent.com/getmatinee/matinee-plugins/dev/plugins/hello-world/"
	if dev != want {
		t.Errorf("dev branch: got %q, want %q", dev, want)
	}

	manifest, err := resolveRegistryRef(main, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	want = "https://raw.githubusercontent.com/getmatinee/matinee-plugins/main/plugins/hello-world/manifest.json"
	if manifest != want {
		t.Errorf("manifest: got %q, want %q", manifest, want)
	}
}

func TestRegistryFetchCandidatesFollowTheChannel(t *testing.T) {
	stable := registryFetchCandidates(DefaultRegistryURL, ChannelStable)
	if len(stable) != 2 || stable[0] != mainRegistry ||
		stable[1] != "https://raw.githubusercontent.com/getmatinee/matinee-plugins/master/registry.json" {
		t.Errorf("stable candidates = %v", stable)
	}

	dev := registryFetchCandidates(DefaultRegistryURL, ChannelDevelopment)
	if len(dev) != 1 || dev[0] != "https://raw.githubusercontent.com/getmatinee/matinee-plugins/dev/registry.json" {
		t.Errorf("development candidates = %v", dev)
	}

	raw := "https://example.com/my/registry.json"
	for _, channel := range []string{ChannelStable, ChannelDevelopment} {
		got := registryFetchCandidates(raw, channel)
		if len(got) != 1 || got[0] != raw {
			t.Errorf("non-github url with channel %s: %v", channel, got)
		}
	}
}

func TestEffectiveChannelForcesCustomRegistriesToStable(t *testing.T) {
	cases := []struct {
		name        string
		url, stored string
		want        string
	}{
		{"the official registry keeps its stable channel", DefaultRegistryURL, ChannelStable, ChannelStable},
		{"the official registry keeps its development channel", DefaultRegistryURL, ChannelDevelopment, ChannelDevelopment},
		{"a custom registry never reads development", "https://example.com/registry.json", ChannelDevelopment, ChannelStable},
		{"a custom registry stays stable", "https://example.com/registry.json", ChannelStable, ChannelStable},
		{"an empty stored channel means stable", DefaultRegistryURL, "", ChannelStable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveChannel(c.url, c.stored); got != c.want {
				t.Errorf("EffectiveChannel(%q, %q) = %q, want %q", c.url, c.stored, got, c.want)
			}
		})
	}
}

func TestCatalogSourcesAlwaysLeadWithTheStockRegistry(t *testing.T) {
	cases := []struct {
		name    string
		custom  []string
		channel string
		want    []RegistrySource
	}{
		{
			"no custom registries still yields the stock catalog",
			nil, ChannelStable,
			[]RegistrySource{{DefaultRegistryURL, ChannelStable}},
		},
		{
			"the chosen development channel applies to the stock registry only",
			[]string{"https://example.com/registry.json"}, ChannelDevelopment,
			[]RegistrySource{
				{DefaultRegistryURL, ChannelDevelopment},
				{"https://example.com/registry.json", ChannelStable},
			},
		},
		{
			"custom registries follow the stock one in their own order",
			[]string{"https://a.example/r.json", "https://b.example/r.json"}, ChannelStable,
			[]RegistrySource{
				{DefaultRegistryURL, ChannelStable},
				{"https://a.example/r.json", ChannelStable},
				{"https://b.example/r.json", ChannelStable},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CatalogSources(c.custom, c.channel); !slices.Equal(got, c.want) {
				t.Errorf("CatalogSources(%v, %q) = %v, want %v", c.custom, c.channel, got, c.want)
			}
		})
	}
}

func TestUpdateAvailableIsStrictlyNewerOnly(t *testing.T) {
	cases := []struct {
		name               string
		installed, catalog string
		want               bool
	}{
		{"a newer catalog version is an update", "0.9.2", "0.10.0", true},
		{"the installed version is never its own update", "0.10.0", "0.10.0", false},
		{"a lagging registry is not an update", "0.10.0", "0.9.2", false},
		{"a pre-release of the installed version is a downgrade", "2.2.1", "2.2.1-rc1", false},
		{"the release over its own pre-release is an update", "2.2.1-rc1", "2.2.1", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := UpdateAvailable(c.installed, c.catalog); got != c.want {
				t.Errorf("UpdateAvailable(%q, %q) = %v, want %v", c.installed, c.catalog, got, c.want)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"2.1.0", "2.2.0", -1},
		{"v2.2.1", "2.2.1", 0},
		{"2.2", "2.2.0", 0},
		{"2.10.0", "2.9.9", 1},
		{"2.2.1-rc1", "2.2.1", -1},
		{"2.2.1", "2.2.1-rc1", 1},
		{"2.2.1-rc1", "2.2.1-rc2", -1},
		{"2.2.1-rc1", "2.2.1-rc1", 0},
		{"1.0.0-beta", "0.9.0", 1},
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestResolveRegistryRefRejectsNonHTTPSchemes(t *testing.T) {
	for _, ref := range []string{"", "file:///etc/", "ftp://example.invalid/x", "http://example.invalid/plugins/x/"} {
		if got, err := resolveRegistryRef(mainRegistry, ref); err == nil {
			t.Errorf("ref %q: expected an error, resolved to %q", ref, got)
		}
	}
}

func TestCheckPluginFileNameRejectsEscapes(t *testing.T) {
	for _, name := range []string{"", ".", "..", "/etc/passwd", "../x.js", "../../../etc/passwd", `dir\x.js`} {
		if err := checkPluginFileName(name); err == nil {
			t.Errorf("name %q: expected an error", name)
		}
	}
	for _, name := range []string{"main.js", "./main.js", "dist/main.js", "icon.png"} {
		if err := checkPluginFileName(name); err != nil {
			t.Errorf("name %q: unexpected error %v", name, err)
		}
	}
}

func TestFetchRegistryRejectsBothOrNeitherSourceAndDownload(t *testing.T) {
	bodies := map[string]string{
		"both":    `{"name":"r","plugins":[{"id":"a","name":"A","versions":[{"version":"1.0.0","source":"a/","download":"https://x/a.zip"}]}]}`,
		"neither": `{"name":"r","plugins":[{"id":"a","name":"A","versions":[{"version":"1.0.0"}]}]}`,
	}
	for name, body := range bodies {
		srv := tlsRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, _, err := FetchRegistry(srv.URL, ChannelStable)
		if err == nil || !strings.Contains(err.Error(), "exactly one of source or download") {
			t.Errorf("%s: error = %v, want the source or download refusal", name, err)
		}
	}
}

func TestInstallFromSourceFetchesManifestAndEntrypoint(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/plugins/demo/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"demo","name":"Demo","version":"1.0.1","main":"main.js"}`))
	})
	mux.HandleFunc("/plugins/demo/main.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("matinee.log('hi')\n"))
	})
	srv := tlsRegistry(t, mux)

	m := testManager(t)
	entry := RegistryEntry{ID: "demo", Name: "Demo", Icon: "https://example.com/icon.png"}
	version := RegistryVersion{Version: "1.0.1", Source: "plugins/demo/"}

	manifest, err := m.Install(entry, version, srv.URL+"/registry.json")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if manifest.Version != "1.0.1" || manifest.IconURL != entry.Icon {
		t.Fatalf("manifest = %+v", manifest)
	}

	names := installedFileNames(t, filepath.Join(m.deps.Dir, "demo"))
	if len(names) != 2 || names[0] != "main.js" || names[1] != "manifest.json" {
		t.Fatalf("installed %v, want exactly [main.js manifest.json]", names)
	}
	if _, err := os.Stat(filepath.Join(m.deps.Dir, "demo.staging")); !os.IsNotExist(err) {
		t.Error("staging directory was left behind")
	}
}

// Manifests naming an entrypoint outside their directory are refused, and a failed install leaves the installed plugin untouched
func TestInstallFromSourceRejectsTraversingEntrypoint(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/evil/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"evil","name":"Evil","version":"1.0.0","main":"../../../etc/passwd"}`))
	})
	srv := tlsRegistry(t, mux)

	m := testManager(t)
	installed := filepath.Join(m.deps.Dir, "evil")
	if err := os.MkdirAll(installed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	entry := RegistryEntry{ID: "evil", Name: "Evil"}
	version := RegistryVersion{Version: "1.0.0", Source: "evil/"}
	if _, err := m.Install(entry, version, srv.URL+"/registry.json"); err == nil {
		t.Fatal("expected the traversing entrypoint to be rejected")
	}
	if _, err := os.Stat(filepath.Join(installed, "keep.txt")); err != nil {
		t.Error("the previously installed plugin was destroyed")
	}
	if _, err := os.Stat(filepath.Join(m.deps.Dir, "evil.staging")); !os.IsNotExist(err) {
		t.Error("staging directory was left behind")
	}
}

func TestInstallFromSourceLeavesNothingBehindWhenTheEntrypointIsMissing(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/p/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"p","name":"P","version":"1.0.0","main":"main.js"}`))
	})
	srv := tlsRegistry(t, mux)

	m := testManager(t)
	entry := RegistryEntry{ID: "p", Name: "P"}
	version := RegistryVersion{Version: "1.0.0", Source: "p/"}
	if _, err := m.Install(entry, version, srv.URL+"/registry.json"); err == nil {
		t.Fatal("expected a missing entrypoint to fail the install")
	}
	if _, err := os.Stat(filepath.Join(m.deps.Dir, "p")); !os.IsNotExist(err) {
		t.Error("a partial install was left on disk")
	}
}

func TestInstallFromZipRequiresChecksum(t *testing.T) {
	m := testManager(t)
	entry := RegistryEntry{ID: "z", Name: "Z"}
	version := RegistryVersion{Version: "1.0.0", Download: "https://example.invalid/z.zip"}
	if _, err := m.Install(entry, version, mainRegistry); err == nil {
		t.Fatal("expected a checksum-less zip version to be rejected")
	}
}

func TestInstallRejectsNonHTTPSource(t *testing.T) {
	m := testManager(t)
	entry := RegistryEntry{ID: "x", Name: "X"}
	version := RegistryVersion{Version: "1.0.0", Source: "file:///etc/"}
	if _, err := m.Install(entry, version, mainRegistry); err == nil {
		t.Fatal("expected a file:// source to be rejected")
	}
}

func installedFileNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestInstallRefusesAManifestScopeTheRegistryDoesNotList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/p/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"p","name":"P","version":"1.0.0","main":"main.js","scopes":["storage","watch-states"]}`))
	})
	mux.HandleFunc("/p/main.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("matinee.log('hi')\n"))
	})
	srv := tlsRegistry(t, mux)

	m := testManager(t)
	entry := RegistryEntry{ID: "p", Name: "P", Scopes: []string{"storage"}}
	version := RegistryVersion{Version: "1.0.0", Source: "p/"}
	_, err := m.Install(entry, version, srv.URL+"/registry.json")
	if err == nil || !strings.Contains(err.Error(), "watch-states") {
		t.Fatalf("error = %v, want the unlisted scope refused", err)
	}
	if _, err := os.Stat(filepath.Join(m.deps.Dir, "p")); !os.IsNotExist(err) {
		t.Error("the refused plugin was installed")
	}

	entry.Scopes = []string{"storage", "watch-states"}
	if _, err := m.Install(entry, version, srv.URL+"/registry.json"); err != nil {
		t.Errorf("a manifest within the listed scopes was refused: %v", err)
	}
}

func TestReadManifestRefusesAScopeThisServerDoesNotKnow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"id":"p","name":"P","version":"1.0.0","scopes":["storage","root-shell"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(dir); err == nil || !strings.Contains(err.Error(), "root-shell") {
		t.Errorf("error = %v, want the unknown scope refused", err)
	}
}

// An install and every load write the manifest back, so an attribute missing from the struct never reaches the settings dialog
func TestEveryConfigAttributeSurvivesTheRewrittenManifest(t *testing.T) {
	config := `[
		{"key":"_server","label":"Server","type":"section","description":"Where to read","collapsed":true},
		{"key":"_run","label":"Copy","type":"button","action":"run","placeholder":"Start"},
		{"key":"user","label":"User","type":"select","required":true,"options_hook":"users"},
		{"key":"_status","label":"Status","type":"info","status_hook":"status"},
		{"key":"servers","label":"Servers","type":"list","add_label":"Add server","remove_hook":"remove","remove_confirm":"Gone",
		 "fields":[{"key":"name","label":"Name","type":"text"}]}
	]`
	dir := t.TempDir()
	manifest := `{"id":"p","name":"P","version":"1.0.0","config":` + config + `}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	read, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(read.Config)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal([]byte(config), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(written, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the rewritten config is\n%s\nwant\n%s", written, config)
	}
}

// Source installs carry no checksum, so the plugin code may never travel over plain http, not even after a redirect
func TestRegistryDownloadsStayOnHTTPS(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/registry.json", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/registry.json", http.StatusFound)
	})
	srv := tlsRegistry(t, mux)
	if _, _, err := FetchRegistry(srv.URL+"/registry.json", ChannelStable); err == nil || !strings.Contains(err.Error(), "leaves https") {
		t.Errorf("error = %v, want the downgrading redirect refused", err)
	}
	if _, _, err := FetchRegistry("http://example.invalid/registry.json", ChannelStable); err == nil {
		t.Error("a plain http registry was fetched")
	}
}

// An update that grows the list of scopes must go back to the admin instead of inheriting the old approval
func TestUnapprovedScopesNameWhatTheAdminDidNotAgreeTo(t *testing.T) {
	entry := RegistryEntry{Scopes: []string{"storage", "network", "watch-states"}}
	if got := entry.UnapprovedScopes([]string{"storage", "network"}); !slices.Equal(got, []string{"watch-states"}) {
		t.Errorf("unapproved = %v, want [watch-states]", got)
	}
	if got := entry.UnapprovedScopes([]string{"network", "watch-states", "storage"}); len(got) != 0 {
		t.Errorf("a full approval left %v", got)
	}
}

// Ids name the plugin's directory, so one that climbs out of it must not reach the disk
func TestInstallRefusesAnIDThatLeavesThePluginDirectory(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/x/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"../x","name":"X","version":"1.0.0","main":"main.js"}`))
	})
	mux.HandleFunc("/x/main.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("matinee.log('x')\n"))
	})
	srv := tlsRegistry(t, mux)

	m := testManager(t)
	outside := filepath.Join(filepath.Dir(m.deps.Dir), "x")
	for _, id := range []string{"../x", ".", "Demo", "a/b", ""} {
		if _, err := m.Install(RegistryEntry{ID: id, Name: "X"}, RegistryVersion{Version: "1.0.0", Source: "x/"}, srv.URL+"/registry.json"); err == nil {
			t.Errorf("id %q installed", id)
		}
	}
	for _, path := range []string{outside, outside + ".staging", m.deps.Dir + ".staging"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s exists after the refused installs", path)
		}
	}

	registry := tlsRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"name":"r","plugins":[{"id":"../db","name":"Db","versions":[{"version":"1.0.0","source":"db/"}]}]}`))
	}))
	if _, _, err := FetchRegistry(registry.URL, ChannelStable); err == nil || !strings.Contains(err.Error(), "kebab-case") {
		t.Errorf("registry with id ../db answered %v", err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"id":"../db","name":"Db","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(dir); err == nil {
		t.Error("manifest with id ../db was read")
	}
}
