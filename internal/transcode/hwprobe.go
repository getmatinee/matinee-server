// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Each candidate backend must encode a tiny synthetic clip before it is chosen, since an encoder plus a device node is no evidence

package transcode

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

const (
	hwProbeTimeout = 15 * time.Second
	hwProbeBudget  = 45 * time.Second
)

// InitArgs and EncArgs are the flags the winning attempt used, so the encoder builder can never disagree with what was proven
type ProbeResult struct {
	OK              bool
	SubtitleOverlay bool
	InitArgs        []string
	EncArgs         []string
	Device          string
	Reason          string
	Took            time.Duration
}

func probeBackends(ctx context.Context, ffmpegPath string, caps *Capabilities, encode probeEncoder) {
	ctx, cancel := context.WithTimeout(ctx, hwProbeBudget)
	defer cancel()

	caps.Probe = map[HWAccel]ProbeResult{}
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		if !caps.hasBackendPrerequisites(hw) {
			continue
		}
		started := time.Now()
		result := probeBackend(ctx, ffmpegPath, caps, hw, encode)
		result.Took = time.Since(started)
		caps.Probe[hw] = result
		if result.OK {
			caps.Selected = hw
			logbuffer.Logf("info", "transcode", "Hardware probe: %s encoded in %s", hw, result.Took.Round(time.Millisecond))
			return
		}
		logbuffer.Logf("warn", "transcode", "Hardware probe: %s is present but could not encode, staying off it. %s", hw, result.Reason)
	}
}

func (c *Capabilities) hasBackendPrerequisites(hw HWAccel) bool {
	if !c.Encoders[h264Encoder(hw)] {
		return false
	}
	switch hw {
	case HWNVENC:
		return c.Host.Nvidia
	case HWQSV:
		return c.Host.QSVByAdapter || c.QSVDevice != ""
	case HWVAAPI:
		return c.VAAPIDevice != ""
	}
	return false
}

func probeBackend(ctx context.Context, ffmpegPath string, caps *Capabilities, hw HWAccel, encode probeEncoder) ProbeResult {
	switch hw {
	case HWNVENC:
		return probeNVENC(ctx, ffmpegPath, caps, encode)
	case HWQSV:
		return probeQSV(ctx, ffmpegPath, caps.QSVDevice, caps.Host.QSVByAdapter, encode)
	case HWVAAPI:
		return probeVAAPI(ctx, ffmpegPath, caps.VAAPIDevice, encode)
	}
	return ProbeResult{Reason: "no probe for this backend"}
}

// Running the whole pipeline makes the driver JIT-compile its CUDA kernels at boot rather than during the first playback
func probeNVENC(ctx context.Context, ffmpegPath string, caps *Capabilities, encode probeEncoder) ProbeResult {
	// The compiled kernel is only reusable when the JIT cache can be written
	if cache := os.Getenv("CUDA_CACHE_PATH"); cache != "" {
		if err := EnsureWritableDir(cache); err != nil {
			logbuffer.Logf("warn", "transcode", "The CUDA cache %q is not writable, so every ffmpeg will re-compile its kernels", cache)
		}
	}
	// The synthetic frames carry PQ and BT.2020 tags, because tonemap_cuda rejects an unknown transfer with EINVAL
	vf := "format=nv12,hwupload,scale_cuda=-2:360:format=yuv420p"
	if caps.hasFilter("tonemap_cuda") {
		vf = "format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,hwupload,scale_cuda=-2:360,tonemap_cuda=tonemap=hable:desat=0:format=nv12:p=bt709:t=bt709:m=bt709"
	}
	init := []string{"-init_hw_device", "cuda=cu", "-filter_hw_device", "cu"}
	enc := []string{"-preset", "p4", "-profile:v", "high"}
	if err := encode(ctx, ffmpegPath, HWNVENC, init, vf, enc); err != nil {
		return ProbeResult{Reason: err.Error()}
	}
	result := ProbeResult{OK: true, InitArgs: init, EncArgs: enc}
	if caps.hasFilter("overlay_cuda") && caps.hasFilter("scale_cuda") {
		if err := probeSubtitleOverlay(ctx, ffmpegPath, caps, init, enc); err == nil {
			result.SubtitleOverlay = true
		} else {
			logbuffer.Logf("warn", "transcode", "CUDA subtitle composition is unavailable, using software burn-in: %v", err)
		}
	}
	return result
}

// Exercises the same alpha upload, reference scaling and overlay graph used during playback
func probeSubtitleOverlay(ctx context.Context, ffmpegPath string, caps *Capabilities, init, enc []string) error {
	ctx, cancel := context.WithTimeout(ctx, hwProbeTimeout)
	defer cancel()
	sources := []bool{false}
	if caps.hasFilter("tonemap_cuda") {
		sources = append(sources, true)
	}
	for _, hdr := range sources {
		chain := "format=yuv420p,hwupload,scale_cuda=-2:360:format=yuv420p"
		burn := burnIn{StreamIndex: 1}
		if hdr {
			burn.Matrix = "bt709"
			chain = "format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,hwupload," +
				strings.Replace(cudaTonemapChain(360, hdrInfo{Transfer: "smpte2084"}), "format=nv12", "format=yuv420p", 1)
		}
		graph := subtitleComposite(chain, burn, true)
		graph = strings.Replace(graph, "[0:1]", "[1:v]", 1)
		args := ffmpegrun.BatchArgs("-filter_complex_threads", "1")
		args = append(args, init...)
		args = append(args, "-f", "lavfi", "-i", "color=black:s=1280x720:r=25:d=1",
			"-f", "lavfi", "-i", "color=white@0.5:s=640x360:r=25:d=1,format=rgba",
			"-filter_complex", graph, "-map", "[vout]", "-c:v", h264Encoder(HWNVENC))
		args = append(args, enc...)
		args = append(args, hwGOPArgs(HWNVENC)...)
		args = append(args, "-b:v", "1000k", "-frames:v", "2", "-f", "framecrc", "-")
		output, err := ffmpegrun.Output(ctx, ffmpegPath, args, ffmpegrun.Playback)
		if err != nil {
			return err
		}
		if !strings.Contains(string(output), "#dimensions 0: 640x360\n") {
			return fmt.Errorf("CUDA subtitle composition did not preserve the 640x360 output dimensions")
		}
	}
	return nil
}

// Low power comes last because VDENC is the only working path on some Intel generations
func probeQSV(ctx context.Context, ffmpegPath, device string, byAdapter bool, encode probeEncoder) ProbeResult {
	vf := "format=nv12,hwupload=extra_hw_frames=16,scale_qsv=-2:360"
	inits := [][]string{
		{"-init_hw_device", "qsv=qs:hw_any,child_device=" + device, "-filter_hw_device", "qs"},
		{"-init_hw_device", "vaapi=va:" + device, "-init_hw_device", "qsv=qs@va", "-filter_hw_device", "qs"},
	}
	// Child devices name a render node, which is read as an adapter number where there are none, so the runtime picks the adapter
	if byAdapter {
		inits = [][]string{{"-init_hw_device", "qsv=qs:hw_any", "-filter_hw_device", "qs"}}
	}
	encs := [][]string{
		{"-preset", "veryfast", "-profile:v", "high"},
		{"-preset", "veryfast", "-profile:v", "high", "-low_power", "1"},
	}
	var last error
	for _, enc := range encs {
		for _, init := range inits {
			if err := encode(ctx, ffmpegPath, HWQSV, init, vf, enc); err == nil {
				return ProbeResult{OK: true, InitArgs: init, EncArgs: enc, Device: device}
			} else {
				last = err
			}
			if ctx.Err() != nil {
				return ProbeResult{Reason: "the probe ran out of time", Device: device}
			}
		}
	}
	return ProbeResult{Reason: probeReason(last), Device: device}
}

// VAAPI rate control differs by driver, so VBR goes first and the driver's own default second
func probeVAAPI(ctx context.Context, ffmpegPath, device string, encode probeEncoder) ProbeResult {
	vf := "format=nv12,hwupload,scale_vaapi=-2:360:format=nv12"
	init := []string{"-init_hw_device", "vaapi=va:" + device, "-filter_hw_device", "va"}
	encs := [][]string{
		{"-profile:v", "high", "-rc_mode", "VBR"},
		{"-profile:v", "high"},
	}
	var last error
	for _, enc := range encs {
		if err := encode(ctx, ffmpegPath, HWVAAPI, init, vf, enc); err == nil {
			return ProbeResult{OK: true, InitArgs: init, EncArgs: enc, Device: device}
		} else {
			last = err
		}
		if ctx.Err() != nil {
			return ProbeResult{Reason: "the probe ran out of time", Device: device}
		}
	}
	return ProbeResult{Reason: probeReason(last), Device: device}
}

// Uses the GOP flags the builder adds, so device open, upload, scale and encode are all proven
func runProbeEncode(ctx context.Context, ffmpegPath string, hw HWAccel, initArgs []string, vf string, encArgs []string) error {
	ctx, cancel := context.WithTimeout(ctx, hwProbeTimeout)
	defer cancel()

	args := ffmpegrun.BatchArgs()
	args = append(args, initArgs...)
	args = append(args,
		"-f", "lavfi", "-i", "color=c=black:s=1280x720:r=25:d=1",
		"-vf", vf,
		"-c:v", h264Encoder(hw),
	)
	args = append(args, encArgs...)
	args = append(args, hwGOPArgs(hw)...)
	args = append(args, "-b:v", "1000k", "-f", "null", "-")
	return ffmpegrun.Run(ctx, ffmpegPath, args, ffmpegrun.Playback)
}

func probeReason(err error) string {
	if err == nil {
		return "no attempt succeeded"
	}
	return err.Error()
}

// Unprobed backends are accepted, which is what the probe-off escape hatch relies on
func (c *Capabilities) probeOK(hw HWAccel) bool {
	if c == nil || c.Probe == nil {
		return true
	}
	result, ok := c.Probe[hw]
	if !ok {
		return true
	}
	return result.OK
}
