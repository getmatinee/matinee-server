// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package fsdiag turns filesystem errors into readable messages that name the uid and permission a failed write needs
package fsdiag

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// Creates and removes a probe file. The directory has to exist, since a missing library root is a finding and nothing to create
func WritableDir(dir string) error {
	file, err := os.CreateTemp(dir, ".matinee-write-test-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// Permission errors name the uid:gid the server runs as, and the message starts with "Failed" for the log classifier
func WriteError(op, path string, err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("Failed to %s %q: permission denied. Matinee runs as uid %d:%d and needs write access here. Fix the directory ownership with chown -R %d:%d and, on an SELinux host, add the :Z label to the mount.",
			op, path, os.Getuid(), os.Getgid(), os.Getuid(), os.Getgid())
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("Failed to %s %q: path does not exist (is the volume mounted?)", op, path)
	case errors.Is(err, syscall.EROFS):
		return fmt.Sprintf("Failed to %s %q: the filesystem is mounted read-only. Mount it writable, or keep metadata in the managed cache and turn NFO files off.", op, path)
	default:
		return fmt.Sprintf("Failed to %s %q: %v", op, path, err)
	}
}

func ReadError(op, path string, err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("Failed to %s %q: permission denied. Matinee runs as uid %d:%d and needs read access here. Fix the directory ownership with chown -R %d:%d or its mode and, on an SELinux host, add the :Z label to the mount.",
			op, path, os.Getuid(), os.Getgid(), os.Getuid(), os.Getgid())
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("Failed to %s %q: path does not exist (is the volume mounted?)", op, path)
	default:
		return fmt.Sprintf("Failed to %s %q: %v", op, path, err)
	}
}

// Adds an i18n code and params to the WriteError message so the admin toast can be localized
func WriteAlert(op, path string, err error) (message, code string, params map[string]string) {
	message = WriteError(op, path, err)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return message, "alerts.permissionDenied", map[string]string{
			"path": path,
			"uid":  strconv.Itoa(os.Getuid()),
			"gid":  strconv.Itoa(os.Getgid()),
		}
	case errors.Is(err, fs.ErrNotExist):
		return message, "alerts.pathMissing", map[string]string{"path": path}
	case errors.Is(err, syscall.EROFS):
		return message, "alerts.readOnlyPath", map[string]string{"path": path}
	default:
		return message, "alerts.writeFailed", map[string]string{"path": path}
	}
}
