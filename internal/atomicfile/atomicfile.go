// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package atomicfile publishes a file in one step, so a reader sees the old content or the new one and never half of either
package atomicfile

import (
	"io/fs"
	"os"
	"path/filepath"
)

// Abort after Commit does nothing, which lets a caller defer it
type Pending struct {
	file    *os.File
	path    string
	replace bool
	done    bool
}

func WriteFile(path string, data []byte, perm fs.FileMode) error {
	return write(path, data, perm, true)
}

// Answers fs.ErrExist and leaves the file somebody else wrote when path is already there
func WriteFileNoReplace(path string, data []byte, perm fs.FileMode) error {
	return write(path, data, perm, false)
}

func Create(path string, perm fs.FileMode) (*Pending, error) {
	return create(path, perm, true)
}

func write(path string, data []byte, perm fs.FileMode, replace bool) error {
	pending, err := create(path, perm, replace)
	if err != nil {
		return err
	}
	defer pending.Abort()
	if _, err := pending.Write(data); err != nil {
		return err
	}
	return pending.Commit()
}

// The leading dot keeps a scan from indexing the temp file, and it sits beside the target since rename is only atomic within one filesystem
func create(path string, perm fs.FileMode, replace bool) (*Pending, error) {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(perm); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return nil, err
	}
	return &Pending{file: file, path: path, replace: replace}, nil
}

func (p *Pending) Write(data []byte) (int, error) {
	return p.file.Write(data)
}

func (p *Pending) Commit() error {
	if p.done {
		return os.ErrClosed
	}
	p.done = true
	err := p.file.Sync()
	if closeErr := p.file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		if p.replace {
			err = os.Rename(p.file.Name(), p.path)
		} else {
			err = renameNoReplace(p.file.Name(), p.path)
		}
	}
	if err != nil {
		_ = os.Remove(p.file.Name())
	}
	return err
}

func (p *Pending) Abort() {
	if p.done {
		return
	}
	p.done = true
	_ = p.file.Close()
	_ = os.Remove(p.file.Name())
}
