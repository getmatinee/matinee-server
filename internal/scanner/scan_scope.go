// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Folder scope of a partial scan, the top-level folders of the library roots that changed

package scanner

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
)

func scanPathsOf(payload map[string]any) []string {
	return payloadPaths(payload, "paths")
}

func payloadPaths(payload map[string]any, key string) []string {
	var paths []string
	switch raw := payload[key].(type) {
	case []any:
		for _, p := range raw {
			if s, ok := p.(string); ok {
				paths = append(paths, s)
			}
		}
	case []string:
		paths = append(paths, raw...)
	}
	return cleanScanPaths(paths)
}

func cleanScanPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
		if p == "" {
			continue
		}
		p = path.Clean(p)
		if p == "." || p == "/" {
			continue
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Roots scanned whole, the unit folders walked per root, and the relative prefixes whose rows the scan may touch
type scanScope struct {
	whole map[string]bool
	units map[string][]string
	rels  []string
	all   bool
}

// Nil means a full scan, which is what every caller outside a scan job gets
func scanScopeOf(ctx context.Context) *scanScope {
	if cache, ok := ctx.Value(scanDiscoveryKey{}).(*scanDiscovery); ok {
		return cache.scope
	}
	return nil
}

func (s *scanScope) dirs(root string) []string {
	if s == nil || s.whole[root] {
		return []string{root}
	}
	return s.units[root]
}

// Exact and case-sensitive on purpose, since SQL LIKE folds ASCII case on SQLite and not on PostgreSQL
func (s *scanScope) coversRel(rel string) bool {
	if s == nil || s.all {
		return true
	}
	for _, prefix := range s.rels {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

func (s *scanScope) empty() bool {
	return s != nil && len(s.rels) == 0 && len(s.whole) == 0
}

// Units are top-level folders of a root. A change that cannot be scanned on its own widens its root to a whole scan
func (r *Scanner) resolveScanScope(ctx context.Context, library *models.Library, paths []string, logf jobLogger) *scanScope {
	var roots []string
	for _, libraryPath := range library.Paths {
		roots = append(roots, filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, libraryPath.Path)))
	}
	scope := &scanScope{whole: map[string]bool{}, units: map[string][]string{}}
	widen := func(root, why string) {
		if !scope.whole[root] {
			logf.Infof("Scanning the whole folder %s, since %s", root, why)
		}
		scope.whole[root] = true
	}
	unitRoot := map[string]string{}
	for _, rel := range paths {
		abs := filepath.Clean(mediapath.Resolve(r.deps.Config.MediaPath, rel))
		root := ""
		for _, candidate := range roots {
			if mediapath.Within(candidate, abs) && len(candidate) > len(root) {
				root = candidate
			}
		}
		if root == "" {
			logf.Debugf("Ignoring %s, no folder of this library holds it", rel)
			continue
		}
		if abs == root {
			scope.whole[root] = true
			continue
		}
		inside, err := filepath.Rel(root, abs)
		if err != nil {
			continue
		}
		first, _, _ := strings.Cut(filepath.ToSlash(inside), "/")
		if mediatype.IsIgnoredDir(first) || (!mediatype.IsAudioLibrary(library.LibraryType) && mediatype.IsExtrasDir(first)) {
			continue
		}
		unitRoot[filepath.Join(root, first)] = root
	}

	audio := mediatype.IsAudioLibrary(library.LibraryType)
	touched := map[string]bool{}
	for unit, root := range unitRoot {
		touched[root] = true
		if info, err := os.Stat(unit); err == nil && !info.IsDir() {
			widen(root, "a file in it changed")
		} else if audio && isDiscFolder(filepath.Base(unit)) {
			widen(root, "it holds the discs of one album")
		}
	}
	if strings.EqualFold(library.LibraryType, "tv") {
		for root := range touched {
			if !scope.whole[root] && r.isTVShowDir(ctx, root) {
				widen(root, "it is one show")
			}
		}
	}
	if audio {
		for unit, root := range unitRoot {
			if scope.whole[root] {
				continue
			}
			for _, sibling := range r.siblingDiscFolders(ctx, root, filepath.Base(unit)) {
				if _, ok := unitRoot[sibling]; !ok {
					unitRoot[sibling] = root
				}
			}
		}
	}

	for unit, root := range unitRoot {
		if scope.whole[root] {
			continue
		}
		scope.rels = append(scope.rels, r.deps.RelativeFromMediaRoot(unit))
		if info, err := os.Stat(unit); err == nil && info.IsDir() {
			scope.units[root] = append(scope.units[root], unit)
		}
	}
	for root := range scope.whole {
		rel := r.deps.RelativeFromMediaRoot(root)
		if rel == "" || rel == "." {
			scope.all = true
		}
		scope.rels = append(scope.rels, rel)
	}
	if len(roots) > 0 && len(scope.whole) == len(roots) {
		return nil
	}
	slices.Sort(scope.rels)
	for root := range scope.units {
		slices.Sort(scope.units[root])
	}
	return scope
}

func isDiscFolder(name string) bool {
	_, ok := metadata.MatchDiscDir(name)
	return ok
}

// Disc folders of one album that sit side by side in a root are one album, so a change to one rescans all of them
func (r *Scanner) siblingDiscFolders(ctx context.Context, root, name string) []string {
	key := discGroupKey(name)
	entries, err := scanReadDir(ctx, root)
	if err != nil {
		return nil
	}
	var siblings []string
	for _, entry := range entries {
		if entry.Name() == name || !entryIsDir(root, entry) || mediatype.IsIgnoredDir(entry.Name()) {
			continue
		}
		if discGroupKey(entry.Name()) == key {
			siblings = append(siblings, filepath.Join(root, entry.Name()))
		}
	}
	return siblings
}

func discGroupKey(name string) string {
	if base, _, ok := discSuffixBase(name); ok {
		return strings.ToLower(base)
	}
	return strings.ToLower(name)
}

func (s *scanScope) describe(logf jobLogger) {
	if s == nil {
		return
	}
	if len(s.rels) == 1 {
		logf.Infof("Scanning the changed folder %s", s.rels[0])
		return
	}
	logf.Infof("Scanning %d changed folders", len(s.rels))
	for _, rel := range s.rels {
		logf.Debugf("Changed folder %s", rel)
	}
}
