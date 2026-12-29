// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Linux finds an NVIDIA driver by its device nodes and Intel or AMD hardware by the DRM render nodes

//go:build linux

package transcode

import "os"

func detectGPUHost() gpuHost {
	host := gpuHost{
		Nodes:        scanRenderNodes(osDeviceFS{}),
		NvidiaAbsent: "no NVIDIA device node is present, so the driver is not reachable from here",
	}
	for _, dev := range []string{"/dev/nvidia0", "/dev/nvidiactl"} {
		if _, err := os.Stat(dev); err == nil {
			host.Nvidia = true
		}
	}
	return host
}

func nvidiaSMIPath() string {
	return "nvidia-smi"
}
