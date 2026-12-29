// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin registry client that fetches registry.json, resolves version references and installs from a source directory or a zip

package plugins

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	registryFetchTimeout  = 15 * time.Second
	pluginZipMax          = 20 << 20
	pluginZipMaxEntries   = 2000
	pluginManifestMax     = 1 << 20
	pluginIconMax         = 2 << 20
	pluginMaxRedirects    = 5
	pluginDownloadTimeout = 60 * time.Second
)

const DefaultRegistryURL = "https://github.com/getmatinee/matinee-plugins"
const (
	ChannelStable      = "stable"
	ChannelDevelopment = "development"
)

func EffectiveChannel(url, chosen string) string {
	if url == DefaultRegistryURL && chosen == ChannelDevelopment {
		return ChannelDevelopment
	}
	return ChannelStable
}

type RegistrySource struct {
	URL     string
	Channel string
}

func CatalogSources(customURLs []string, channel string) []RegistrySource {
	sources := make([]RegistrySource, 0, len(customURLs)+1)
	sources = append(sources, RegistrySource{URL: DefaultRegistryURL, Channel: EffectiveChannel(DefaultRegistryURL, channel)})
	for _, url := range customURLs {
		sources = append(sources, RegistrySource{URL: url, Channel: EffectiveChannel(url, channel)})
	}
	return sources
}

type Registry struct {
	Name    string          `json:"name"`
	Plugins []RegistryEntry `json:"plugins"`
}

type RegistryEntry struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Author      string            `json:"author,omitempty"`
	Homepage    string            `json:"homepage,omitempty"`
	Icon        string            `json:"icon,omitempty"`
	Scopes      []string          `json:"scopes,omitempty"`
	Versions    []RegistryVersion `json:"versions"`
}

type RegistryVersion struct {
	Version    string `json:"version"`
	MatineeMin string `json:"matinee_min,omitempty"`
	Source     string `json:"source,omitempty"`
	Download   string `json:"download,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

var pluginIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Ids name the plugin's directory, so one that is not plain kebab-case could point outside the plugins folder
func validPluginID(id string) bool {
	return pluginIDRe.MatchString(id)
}

var githubRepoPattern = regexp.MustCompile(`^https://github\.com/([^/]+)/([^/]+?)(?:\.git)?/?$`)

func registryFetchCandidates(url, channel string) []string {
	if m := githubRepoPattern.FindStringSubmatch(url); m != nil {
		if channel == ChannelDevelopment {
			return []string{
				fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/dev/registry.json", m[1], m[2]),
			}
		}
		return []string{
			fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/main/registry.json", m[1], m[2]),
			fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/master/registry.json", m[1], m[2]),
		}
	}
	return []string{url}
}

func FetchRegistry(rawURL, channel string) (*Registry, string, error) {
	var lastErr error
	for _, candidate := range registryFetchCandidates(rawURL, channel) {
		reg, err := fetchRegistryURL(candidate)
		if err == nil {
			return reg, candidate, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}

func fetchRegistryURL(rawURL string) (*Registry, error) {
	if !strings.HasPrefix(rawURL, "https://") {
		return nil, fmt.Errorf("registry %q must be https", rawURL)
	}
	resp, err := registryHTTPClient(registryFetchTimeout).Get(rawURL)
	if err != nil {
		return nil, fmt.Errorf("registry not reachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	var reg Registry
	if err := json.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("registry index is not valid JSON: %w", err)
	}
	for _, p := range reg.Plugins {
		if p.ID == "" || p.Name == "" || len(p.Versions) == 0 {
			return nil, fmt.Errorf("registry entry %q is missing id, name or versions", p.Name)
		}
		if !validPluginID(p.ID) {
			return nil, fmt.Errorf("registry entry id %q is not lowercase kebab-case", p.ID)
		}
		for _, v := range p.Versions {
			if (v.Source == "") == (v.Download == "") {
				return nil, fmt.Errorf("registry entry %q version %q must set exactly one of source or download", p.ID, v.Version)
			}
		}
	}
	return &reg, nil
}

func (e RegistryEntry) UnapprovedScopes(approved []string) []string {
	var missing []string
	for _, scope := range e.Scopes {
		if !slices.Contains(approved, scope) {
			missing = append(missing, scope)
		}
	}
	return missing
}

func (e RegistryEntry) LatestCompatible(serverVersion string) *RegistryVersion {
	var best *RegistryVersion
	for idx := range e.Versions {
		v := &e.Versions[idx]
		if v.MatineeMin != "" && CompareVersions(serverVersion, v.MatineeMin) < 0 {
			continue
		}
		if best == nil || CompareVersions(v.Version, best.Version) > 0 {
			best = v
		}
	}
	return best
}

// Equal or older is not an update, so a lagging registry never dresses a downgrade up as one
func UpdateAvailable(installed, latest string) bool {
	return CompareVersions(latest, installed) > 0
}

// Pre-release suffixes sort below the bare release, so "2.2.1-rc1" comes before "2.2.1"
func CompareVersions(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(a, "v"), ".")
	pb := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var ca, cb string
		if i < len(pa) {
			ca = strings.TrimSpace(pa[i])
		}
		if i < len(pb) {
			cb = strings.TrimSpace(pb[i])
		}
		na, sa := splitVersionComponent(ca)
		nb, sb := splitVersionComponent(cb)
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
		if sa != sb {
			if sa == "" {
				return 1
			}
			if sb == "" || sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func splitVersionComponent(c string) (int, string) {
	i := 0
	for i < len(c) && c[i] >= '0' && c[i] <= '9' {
		i++
	}
	n, _ := strconv.Atoi(c[:i])
	return n, c[i:]
}

func (m *Manager) Install(entry RegistryEntry, version RegistryVersion, baseURL string) (Manifest, error) {
	if version.Source != "" {
		return m.installFromSource(entry, version, baseURL)
	}
	return m.installFromZip(entry, version, baseURL)
}

func (m *Manager) installFromSource(entry RegistryEntry, version RegistryVersion, baseURL string) (Manifest, error) {
	var manifest Manifest

	srcBase, err := resolveRegistryRef(baseURL, ensureTrailingSlash(version.Source))
	if err != nil {
		return manifest, err
	}
	client := registryHTTPClient(pluginDownloadTimeout)

	manifestURL, err := resolveRegistryRef(srcBase, "manifest.json")
	if err != nil {
		return manifest, err
	}
	raw, err := fetchLimited(client, manifestURL, pluginManifestMax)
	if err != nil {
		return manifest, err
	}

	staging, dest, cleanup, err := m.stagePluginDir(entry.ID)
	if err != nil {
		return manifest, err
	}

	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), raw, 0o644); err != nil {
		cleanup()
		return manifest, err
	}
	manifest, err = validateStagedManifest(staging, entry)
	if err != nil {
		cleanup()
		return manifest, err
	}

	if err := fetchStaged(client, srcBase, staging, manifest.Main, pluginZipMax); err != nil {
		cleanup()
		return manifest, err
	}
	if manifest.Icon != "" {
		if err := fetchStaged(client, srcBase, staging, manifest.Icon, pluginIconMax); err != nil {
			cleanup()
			return manifest, err
		}
	}
	manifest.IconURL = entry.Icon
	return m.finalizeInstall(entry, manifest, staging, staging, dest)
}

func (m *Manager) installFromZip(entry RegistryEntry, version RegistryVersion, baseURL string) (Manifest, error) {
	var manifest Manifest

	if version.SHA256 == "" {
		return manifest, fmt.Errorf("registry version %q provides no sha256 checksum for its download", version.Version)
	}

	downloadURL, err := resolveRegistryRef(baseURL, version.Download)
	if err != nil {
		return manifest, err
	}
	client := registryHTTPClient(pluginDownloadTimeout)
	resp, err := client.Get(downloadURL)
	if err != nil {
		return manifest, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return manifest, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, pluginZipMax+1))
	if err != nil {
		return manifest, err
	}
	if len(data) > pluginZipMax {
		return manifest, fmt.Errorf("plugin archive exceeds %d MB", pluginZipMax>>20)
	}

	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), version.SHA256) {
		return manifest, fmt.Errorf("checksum mismatch: archive does not match the registry entry")
	}

	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return manifest, fmt.Errorf("archive is not a valid zip: %w", err)
	}

	staging, dest, cleanup, err := m.stagePluginDir(entry.ID)
	if err != nil {
		return manifest, err
	}

	if err := extractZipArchive(reader, staging); err != nil {
		cleanup()
		return manifest, err
	}
	root := staging
	if _, err := os.Stat(filepath.Join(root, "manifest.json")); err != nil {
		entries, dirErr := os.ReadDir(staging)
		if dirErr == nil && len(entries) == 1 && entries[0].IsDir() {
			root = filepath.Join(staging, entries[0].Name())
		}
	}

	manifest, err = validateStagedManifest(root, entry)
	if err != nil {
		cleanup()
		return manifest, err
	}
	manifest.IconURL = entry.Icon
	return m.finalizeInstall(entry, manifest, root, staging, dest)
}

func (m *Manager) stagePluginDir(pluginID string) (staging, dest string, cleanup func(), err error) {
	if !validPluginID(pluginID) {
		return "", "", nil, fmt.Errorf("plugin id %q is not lowercase kebab-case", pluginID)
	}
	dest = filepath.Join(m.deps.Dir, pluginID)
	staging = dest + ".staging"
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return "", "", nil, err
	}
	return staging, dest, func() { _ = os.RemoveAll(staging) }, nil
}

// The admin approves the scopes the registry lists, so a manifest may ask for those and nothing more
func validateStagedManifest(root string, entry RegistryEntry) (Manifest, error) {
	manifest, err := ReadManifest(root)
	if err != nil {
		return manifest, err
	}
	if manifest.ID != entry.ID {
		return manifest, fmt.Errorf("manifest id %q does not match registry id %q", manifest.ID, entry.ID)
	}
	for _, scope := range manifest.Scopes {
		if !slices.Contains(entry.Scopes, scope) {
			return manifest, fmt.Errorf("manifest asks for scope %q, which the registry entry does not list", scope)
		}
	}
	return manifest, nil
}

func (m *Manager) finalizeInstall(entry RegistryEntry, manifest Manifest, srcRoot, staging, dest string) (Manifest, error) {
	merged, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(srcRoot, "manifest.json"), merged, 0o644); err != nil {
		_ = os.RemoveAll(staging)
		return manifest, err
	}
	if err := m.Unload(entry.ID); err != nil {
		_ = os.RemoveAll(staging)
		return manifest, err
	}
	_ = os.RemoveAll(dest)
	if err := os.Rename(srcRoot, dest); err != nil {
		_ = os.RemoveAll(staging)
		return manifest, err
	}
	_ = os.RemoveAll(staging)
	return manifest, nil
}

func resolveRegistryRef(baseURL, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("registry reference is empty")
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("registry URL %q is not valid: %w", baseURL, err)
	}
	rel, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("registry reference %q is not valid: %w", ref, err)
	}
	resolved := base.ResolveReference(rel)
	if resolved.Scheme != "https" {
		return "", fmt.Errorf("registry reference %q must resolve to https, got %q", ref, resolved.Scheme)
	}
	return resolved.String(), nil
}

func ensureTrailingSlash(ref string) string {
	if ref == "" || strings.HasSuffix(ref, "/") {
		return ref
	}
	return ref + "/"
}

// Registries resolve through the plugin dial guard too, and tests swap in the transport of their TLS server
var registryTransport http.RoundTripper = guardedTransport(false)

// Registry indexes and plugin code travel over https only, redirects included, since source installs carry no checksum
func registryHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: registryTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= pluginMaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to %q leaves https", req.URL.Scheme)
			}
			return nil
		},
	}
}

func fetchLimited(client *http.Client, rawURL string, max int64) ([]byte, error) {
	resp, err := client.Get(rawURL)
	if err != nil {
		return nil, fmt.Errorf("fetching %s failed: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s returned HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s exceeds %d bytes", rawURL, max)
	}
	return data, nil
}

func fetchStaged(client *http.Client, srcBase, staging, name string, max int64) error {
	if err := checkPluginFileName(name); err != nil {
		return err
	}
	target := filepath.Join(staging, filepath.Clean(name))
	if !strings.HasPrefix(target, filepath.Clean(staging)+string(os.PathSeparator)) {
		return fmt.Errorf("plugin file %q escapes the plugin directory", name)
	}
	fileURL, err := resolveRegistryRef(srcBase, name)
	if err != nil {
		return err
	}
	data, err := fetchLimited(client, fileURL, max)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o644)
}

func checkPluginFileName(name string) error {
	if name == "" {
		return fmt.Errorf("plugin file name is empty")
	}
	if filepath.IsAbs(name) || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return fmt.Errorf("plugin file %q must be a relative path", name)
	}
	cleaned := filepath.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("plugin file %q must not escape the plugin directory", name)
	}
	return nil
}

func (m *Manager) Remove(pluginID string) error {
	if err := m.Unload(pluginID); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.loadErrors, pluginID)
	m.mu.Unlock()
	if pluginID != "" && !strings.ContainsAny(pluginID, "/\\") {
		return os.RemoveAll(filepath.Join(m.deps.Dir, pluginID))
	}
	return nil
}

// Download cap bounds only the compressed bytes, so entry count and expanded total are capped here against zip bombs
func extractZipArchive(reader *zip.Reader, dest string) error {
	if len(reader.File) > pluginZipMaxEntries {
		return fmt.Errorf("archive holds %d entries, more than the %d allowed", len(reader.File), pluginZipMaxEntries)
	}
	remaining := int64(pluginZipMax)
	for _, file := range reader.File {
		written, err := extractZipFile(file, dest, remaining+1)
		if err != nil {
			return err
		}
		remaining -= written
		if remaining < 0 {
			return fmt.Errorf("archive expands past %d MB", pluginZipMax>>20)
		}
	}
	return nil
}

func extractZipFile(file *zip.File, dest string, limit int64) (int64, error) {
	cleaned := filepath.Clean(file.Name)
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return 0, fmt.Errorf("archive contains an unsafe path: %s", file.Name)
	}
	target := filepath.Join(dest, cleaned)
	if !strings.HasPrefix(target, filepath.Clean(dest)+string(os.PathSeparator)) {
		return 0, fmt.Errorf("archive contains an unsafe path: %s", file.Name)
	}
	if file.FileInfo().IsDir() {
		return 0, os.MkdirAll(target, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	src, err := file.Open()
	if err != nil {
		return 0, err
	}
	defer src.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	return io.Copy(out, io.LimitReader(src, limit))
}
