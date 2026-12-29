// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Windows finds an NVIDIA driver by its encode library in the system directory, and Quick Sync by letting ffmpeg open the adapter

//go:build windows

package transcode

import (
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func systemFile(name string) (string, bool) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", false
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	return path, true
}

func detectGPUHost() gpuHost {
	_, nvidia := systemFile("nvEncodeAPI64.dll")
	return gpuHost{
		Nvidia:       nvidia,
		QSVByAdapter: true,
		NvidiaAbsent: "nvEncodeAPI64.dll is not in the system directory, so no NVIDIA driver is installed",
	}
}

// The driver installs the tool into the system directory, which a service started with a trimmed PATH may not search
func nvidiaSMIPath() string {
	if path, err := exec.LookPath("nvidia-smi"); err == nil {
		return path
	}
	if path, ok := systemFile("nvidia-smi.exe"); ok {
		return path
	}
	return "nvidia-smi"
}
