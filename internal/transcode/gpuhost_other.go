// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Platforms without a hardware path here report no GPU, so the transcoder stays on software encoding

//go:build !linux && !windows

package transcode

func detectGPUHost() gpuHost {
	return gpuHost{NvidiaAbsent: "NVIDIA hardware encoding is not offered on this platform"}
}

func nvidiaSMIPath() string {
	return "nvidia-smi"
}
