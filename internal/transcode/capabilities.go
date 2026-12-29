// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Detects the ffmpeg build's encoders, filters and render nodes, picks the hardware encoder and reads GPU stats

package transcode

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
)

type HWAccel string

const (
	HWNone  HWAccel = "none"
	HWNVENC HWAccel = "nvenc"
	HWQSV   HWAccel = "qsv"
	HWVAAPI HWAccel = "vaapi"
)

// Probe is written once before any reader exists, so the admin override's shallow copy may share it. Host is what the platform reported
type Capabilities struct {
	Encoders    map[string]bool
	Filters     map[string]bool
	Selected    HWAccel
	VAAPIDevice string
	QSVDevice   string
	Host        gpuHost
	Probe       map[HWAccel]ProbeResult
}

func (c *Capabilities) hasFilter(name string) bool {
	return c != nil && c.Filters[name]
}

func detectCapabilities(ctx context.Context, env detection, ffmpegPath string, probe bool) *Capabilities {
	ffmpegPath = ffmpegBin(ffmpegPath)
	caps := &Capabilities{
		Encoders: map[string]bool{},
		Filters:  map[string]bool{},
		Selected: HWNone,
		Host:     env.host,
	}
	if node, ok := pickRenderNode(caps.Host.Nodes, HWVAAPI); ok {
		caps.VAAPIDevice = node.Path
	}
	if node, ok := pickRenderNode(caps.Host.Nodes, HWQSV); ok {
		caps.QSVDevice = node.Path
	}
	caps.warnAboutUnusableNodes()

	encoders, err := env.list(ctx, ffmpegPath, "-encoders")
	if err != nil {
		// Without this list every hardware check says no, so a broken ffmpeg would look like software encoding
		logbuffer.Logf("warn", "transcode", "Could not read the ffmpeg capabilities, assuming software encoding: %v", err)
		return caps
	}
	for _, name := range encoders {
		caps.Encoders[name] = true
	}
	// Absence here only costs a filter, since the encoder list already proved ffmpeg runs
	filters, _ := env.list(ctx, ffmpegPath, "-filters")
	for _, name := range filters {
		caps.Filters[name] = true
	}

	if probe {
		// Selection happens inside the probe, since a backend is only chosen once it has really encoded something
		probeBackends(ctx, ffmpegPath, caps, env.encode)
		return caps
	}

	// First match wins, so the order is the preference order
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		if caps.supports(hw) {
			caps.Selected = hw
			break
		}
	}

	return caps
}

func (c *Capabilities) supports(hw HWAccel) bool {
	if c == nil {
		return false
	}
	switch hw {
	case HWNVENC:
		return c.Encoders["h264_nvenc"] && c.Host.Nvidia && c.probeOK(HWNVENC)
	case HWQSV:
		return c.Encoders["h264_qsv"] && c.qsvReachable() && c.probeOK(HWQSV)
	case HWVAAPI:
		return c.Encoders["h264_vaapi"] && c.VAAPIDevice != "" && c.probeOK(HWVAAPI)
	default:
		return false
	}
}

// Quick Sync by adapter has no node to show for it, so there only an encode the boot probe ran counts
func (c *Capabilities) qsvReachable() bool {
	if c.Host.QSVByAdapter {
		return c.Probe[HWQSV].OK
	}
	return c.QSVDevice != ""
}

func h264Encoder(hw HWAccel) string {
	switch hw {
	case HWNVENC:
		return "h264_nvenc"
	case HWQSV:
		return "h264_qsv"
	case HWVAAPI:
		return "h264_vaapi"
	default:
		return "libx264"
	}
}

func hwAccelFromName(name string) HWAccel {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "nvenc":
		return HWNVENC
	case "qsv":
		return HWQSV
	case "vaapi":
		return HWVAAPI
	}
	return HWNone
}

// The settings page shows this next to a disabled option
func (c *Capabilities) unavailableReason(hw HWAccel) string {
	if c == nil {
		return "the transcoder has not finished detecting hardware"
	}
	if hw == HWNone {
		return "that is not a hardware encoder"
	}
	if hw == HWVAAPI && c.Host.QSVByAdapter {
		return "VAAPI is a Linux interface and is not offered on this platform"
	}
	if !c.Encoders[h264Encoder(hw)] {
		return h264Encoder(hw) + " is not in this ffmpeg build"
	}
	switch hw {
	case HWNVENC:
		if !c.Host.Nvidia {
			return c.Host.NvidiaAbsent
		}
	case HWQSV:
		if c.Host.QSVByAdapter && c.Probe == nil {
			return "Quick Sync is offered on this platform only after the boot probe encoded with it, and the probe is switched off"
		}
		if !c.Host.QSVByAdapter && c.QSVDevice == "" {
			return "no Intel render node this process can open was found" + c.nodeHint()
		}
	case HWVAAPI:
		if c.VAAPIDevice == "" {
			return "no Intel or AMD render node this process can open was found" + c.nodeHint()
		}
	}
	if result, ok := c.Probe[hw]; ok && !result.OK {
		return "the boot probe could not encode with it. " + result.Reason
	}
	return ""
}

// "None found" on a host that clearly has a GPU is the confusing case, so name what is there
func (c *Capabilities) nodeHint() string {
	if len(c.Host.Nodes) == 0 {
		return ", and this container has no /dev/dri at all"
	}
	var parts []string
	for _, node := range c.Host.Nodes {
		state := "usable"
		if !node.Openable {
			state = "not openable"
		}
		parts = append(parts, node.String()+" is "+state)
	}
	return ", the host offers " + strings.Join(parts, ", ")
}

func (c *Capabilities) Availability() map[string]bool {
	out := map[string]bool{}
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		out[string(hw)] = c.supports(hw)
	}
	return out
}

func (c *Capabilities) Reasons() map[string]string {
	out := map[string]string{}
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		if !c.supports(hw) {
			out[string(hw)] = c.unavailableReason(hw)
		}
	}
	return out
}

func (c *Capabilities) DeviceSummaries() []string {
	out := make([]string, 0, len(c.Host.Nodes))
	for _, node := range c.Host.Nodes {
		summary := node.String()
		if !node.Openable {
			summary += ", cannot be opened by this process"
		}
		out = append(out, summary)
	}
	return out
}

func (c *Capabilities) Summary() string {
	switch c.Selected {
	case HWNVENC:
		return "NVIDIA NVENC hardware encoding"
	case HWQSV:
		return "Intel Quick Sync (QSV) hardware encoding"
	case HWVAAPI:
		return "VAAPI hardware encoding (" + c.VAAPIDevice + ")"
	default:
		return "software (libx264) encoding"
	}
}

// Failure travels, because a silent empty list makes a broken ffmpeg look like a host without hardware
func parseList(ctx context.Context, ffmpegPath, flag string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	out, err := ffmpegrun.Output(ctx, ffmpegPath, []string{"-hide_banner", flag}, ffmpegrun.Playback)
	if err != nil {
		return nil, err
	}
	return parseCapabilityList(string(out)), nil
}

// The flag column comes first. Header lines have no clean second column and drop out
func parseCapabilityList(out string) []string {
	var names []string
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.ContainsAny(fields[1], " :=") {
			continue
		}
		names = append(names, fields[1])
	}
	return names
}

// The fix is a group the operator has to add, and nothing else will tell them
func (c *Capabilities) warnAboutUnusableNodes() {
	groups, _ := os.Getgroups()
	for _, node := range c.Host.Nodes {
		if node.Openable || node.VendorID == vendorNVIDIA {
			continue
		}
		logbuffer.Logf("warn", "transcode",
			"%s exists but this process cannot open it as uid %d groups %v, so its hardware encoding stays unavailable. Add the host render group, with group_add on Docker or keep-groups on rootless Podman. The error was %s",
			node, os.Getuid(), groups, node.OpenErr)
	}
}

// Nil marks a reading the card does not report
type GPUStats struct {
	Name        string
	GPUUtil     *int
	EncoderUtil *int
	DecoderUtil *int
	TempC       *int
	MemUsedMB   *int
	MemTotalMB  *int
}

// ok is false when nvidia-smi is missing or unparseable, so callers can hide the panel
func NvidiaGPUStats(ctx context.Context) (GPUStats, bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	out, err := ffmpegrun.Output(ctx, nvidiaSMIPath(), []string{
		"--query-gpu=name,utilization.gpu,utilization.encoder,utilization.decoder,temperature.gpu,memory.used,memory.total",
		"--format=csv,noheader,nounits",
	}, ffmpegrun.Playback)
	if err != nil {
		return GPUStats{}, false
	}
	return parseNvidiaGPUStats(string(out))
}

// Newer drivers print the temperature with decimals, and a reading the card lacks prints as N/A
func parseNvidiaGPUStats(out string) (GPUStats, bool) {
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Split(line, ",")
	if len(fields) < 7 {
		return GPUStats{}, false
	}
	number := func(s string) *int {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return nil
		}
		n := int(math.Round(f))
		return &n
	}
	return GPUStats{
		Name:        strings.TrimSpace(fields[0]),
		GPUUtil:     number(fields[1]),
		EncoderUtil: number(fields[2]),
		DecoderUtil: number(fields[3]),
		TempC:       number(fields[4]),
		MemUsedMB:   number(fields[5]),
		MemTotalMB:  number(fields[6]),
	}, true
}
