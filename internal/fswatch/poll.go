// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Compares the folders of a root on a schedule, for file systems that do not report changes made elsewhere

package fswatch

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var errNotFolder = errors.New("the library root is not a folder")

type pollFolder struct {
	mtime     time.Time
	sig       uint64
	unsettled bool
}

// Top and topFiles hold the root listing the last emitted batch was based on, lastTop and lastFiles the newest one
type poller struct {
	root      Root
	folders   map[string]*pollFolder
	seen      map[string]string
	top       map[string]bool
	topFiles  uint64
	lastTop   map[string]bool
	lastFiles uint64
	changedAt time.Time
}

// Takes a snapshot and reports nothing, since what was there before the server started is the scan's business
func newPoller(ctx context.Context, root Root) (*poller, error) {
	info, err := os.Stat(root.Path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errNotFolder
	}
	p := &poller{root: root, folders: map[string]*pollFolder{}, seen: map[string]string{}}
	p.add(ctx, root.Path, false)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.top, p.topFiles = p.lastTop, p.lastFiles
	return p, nil
}

func (p *poller) add(ctx context.Context, dir string, unsettled bool) {
	if ctx.Err() != nil {
		return
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return
	}
	if owner, ok := p.seen[resolved]; ok && owner != dir {
		return
	}
	info, err := os.Stat(dir)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	p.seen[resolved] = dir
	sig, subdirs := p.listing(dir, entries)
	p.folders[dir] = &pollFolder{mtime: info.ModTime(), sig: sig, unsettled: unsettled}
	if unsettled {
		p.changedAt = time.Now()
	}
	for _, sub := range subdirs {
		if _, known := p.folders[sub]; !known {
			p.add(ctx, sub, unsettled)
		}
	}
}

// Hashes the subfolders and the media and subtitle files with their size and time, and nothing else the folder holds
func (p *poller) listing(dir string, entries []os.DirEntry) (uint64, []string) {
	sum := fnv.New64a()
	rootFiles := fnv.New64a()
	isRoot := dir == p.root.Path
	var subdirs []string
	names := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if isDirEntry(dir, entry) {
			if prunedDir(p.root.LibraryType, name) {
				continue
			}
			subdirs = append(subdirs, filepath.Join(dir, name))
			names[name] = true
			fmt.Fprintf(sum, "d:%s\x00", name)
			continue
		}
		if !countsAsMedia(p.root.LibraryType, name) {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		line := fmt.Sprintf("f:%s\x00%d\x00%d\x00", name, info.Size(), info.ModTime().UnixNano())
		sum.Write([]byte(line))
		rootFiles.Write([]byte(line))
	}
	if isRoot {
		p.lastTop, p.lastFiles = names, rootFiles.Sum64()
	}
	return sum.Sum64(), subdirs
}

func (p *poller) drop(dir string) {
	prefix := dir + string(filepath.Separator)
	for folder := range p.folders {
		if folder == dir || strings.HasPrefix(folder, prefix) {
			delete(p.folders, folder)
		}
	}
	for resolved, folder := range p.seen {
		if folder == dir || strings.HasPrefix(folder, prefix) {
			delete(p.seen, resolved)
		}
	}
}

func (p *poller) unsettled() bool {
	for _, f := range p.folders {
		if f.unsettled {
			return true
		}
	}
	return false
}

// Full sweeps stat every folder and list only those whose time moved. Folders are reported once two listings in a row agree
func (p *poller) sweep(ctx context.Context, full bool) ([]string, bool, error) {
	dirs := make([]string, 0, len(p.folders))
	for dir := range p.folders {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	units := map[string]bool{}
	whole := false
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		f, ok := p.folders[dir]
		if !ok || (!full && !f.unsettled) {
			continue
		}
		info, err := os.Stat(dir)
		if err == nil && !info.IsDir() {
			err = errNotFolder
		}
		if err != nil {
			if dir == p.root.Path {
				return nil, false, err
			}
			p.drop(dir)
			continue
		}
		if info.ModTime().Equal(f.mtime) && !f.unsettled {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		f.mtime = info.ModTime()
		sig, subdirs := p.listing(dir, entries)
		listed := map[string]bool{}
		for _, sub := range subdirs {
			listed[sub] = true
			if _, known := p.folders[sub]; !known {
				p.add(ctx, sub, true)
			}
		}
		for folder := range p.folders {
			if filepath.Dir(folder) == dir && folder != dir && !listed[folder] {
				p.drop(folder)
			}
		}
		if sig != f.sig {
			f.sig = sig
			f.unsettled = true
			p.changedAt = time.Now()
			continue
		}
		if !f.unsettled {
			continue
		}
		f.unsettled = false
		if dir != p.root.Path {
			if unit, inRoot := unitOf(p.root.Path, dir, true); inRoot && unit != "" {
				units[unit] = true
			}
			continue
		}
		for name := range p.lastTop {
			if !p.top[name] {
				units[filepath.Join(dir, name)] = true
			}
		}
		for name := range p.top {
			if !p.lastTop[name] {
				units[filepath.Join(dir, name)] = true
			}
		}
		if p.lastFiles != p.topFiles {
			whole = true
		}
		p.top, p.topFiles = p.lastTop, p.lastFiles
	}
	if whole {
		return nil, true, nil
	}
	out := make([]string, 0, len(units))
	for unit := range units {
		out = append(out, unit)
	}
	sort.Strings(out)
	return out, false, nil
}
