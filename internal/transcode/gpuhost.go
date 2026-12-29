// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// What a platform reports about its GPUs before ffmpeg encodes on one, and where the detection gets its facts from

package transcode

import "context"

// QSVByAdapter is set where Quick Sync opens the adapter by itself and no render node exists. NvidiaAbsent is the reason shown when Nvidia is false
type gpuHost struct {
	Nvidia       bool
	Nodes        []RenderNode
	QSVByAdapter bool
	NvidiaAbsent string
}

type probeEncoder func(ctx context.Context, ffmpegPath string, hw HWAccel, initArgs []string, vf string, encArgs []string) error

// Tests stand in for another platform and its ffmpeg through these three
type detection struct {
	host   gpuHost
	list   func(ctx context.Context, ffmpegPath, flag string) ([]string, error)
	encode probeEncoder
}

func hostDetection() detection {
	return detection{host: detectGPUHost(), list: parseList, encode: runProbeEncode}
}
