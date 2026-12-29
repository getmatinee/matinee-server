// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Runs the hardware detection against a stand-in platform and ffmpeg, for the choices a Windows host and a Linux host make

package transcode

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Encoders of the ffmpeg build-windows.sh configures, in the layout "ffmpeg -encoders" prints. It has no VAAPI and no AMF
const windowsEncoderListing = `Encoders:
 V..... = Video
 A..... = Audio
 ------
 V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)
 V..... h264_qsv             H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10 (Intel Quick Sync Video acceleration) (codec h264)
 V....D libx264              libx264 H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10 (codec h264)
 A....D aac                  AAC (Advanced Audio Coding)
`

type probeAttempt struct {
	hw   HWAccel
	init string
}

// Every probe encode is recorded, and the ones whose init arguments contain a working string succeed
func standInDetection(host gpuHost, listing string, working ...string) (detection, *[]probeAttempt) {
	attempts := &[]probeAttempt{}
	return detection{
		host: host,
		list: func(_ context.Context, _, flag string) ([]string, error) {
			if flag != "-encoders" {
				return nil, nil
			}
			return parseCapabilityList(listing), nil
		},
		encode: func(_ context.Context, _ string, hw HWAccel, initArgs []string, _ string, _ []string) error {
			init := strings.Join(initArgs, " ")
			*attempts = append(*attempts, probeAttempt{hw, init})
			if slices.ContainsFunc(working, func(part string) bool { return strings.Contains(init, part) }) {
				return nil
			}
			return errors.New("Device creation failed: -1313558101")
		},
	}, attempts
}

var windowsHost = gpuHost{QSVByAdapter: true, NvidiaAbsent: "nvEncodeAPI64.dll is not in the system directory, so no NVIDIA driver is installed"}

func TestWindowsPicksNVENCWhenTheDriverLibraryIsThereAndEncodes(t *testing.T) {
	host := windowsHost
	host.Nvidia = true
	env, attempts := standInDetection(host, windowsEncoderListing, "cuda=cu")
	caps := detectCapabilities(t.Context(), env, "ffmpeg.exe", true)
	if caps.Selected != HWNVENC {
		t.Fatalf("selected %s, want nvenc", caps.Selected)
	}
	if len(*attempts) != 1 || (*attempts)[0].hw != HWNVENC {
		t.Errorf("probed %v, want the one NVENC encode and nothing after it", *attempts)
	}
}

func TestWindowsQuickSyncOpensTheAdapterWithoutADevicePath(t *testing.T) {
	env, attempts := standInDetection(windowsHost, windowsEncoderListing, "qsv=qs:hw_any")
	caps := detectCapabilities(t.Context(), env, "ffmpeg.exe", true)
	if caps.Selected != HWQSV || !caps.supports(HWQSV) {
		t.Fatalf("selected %s, want qsv", caps.Selected)
	}
	want := "-init_hw_device qsv=qs:hw_any -filter_hw_device qs"
	for _, attempt := range *attempts {
		if attempt.hw == HWNVENC {
			t.Errorf("NVENC was probed without the driver library: %v", attempt)
		}
		if attempt.hw == HWQSV && attempt.init != want {
			t.Errorf("Quick Sync was opened with %q, want %q, since a device path is read as an adapter number there", attempt.init, want)
		}
	}
	if got := strings.Join(caps.Probe[HWQSV].InitArgs, " "); got != want {
		t.Errorf("playback would open Quick Sync with %q, want what the probe proved, %q", got, want)
	}
	if reason := caps.unavailableReason(HWNVENC); reason != windowsHost.NvidiaAbsent {
		t.Errorf("NVENC reason = %q, want the missing driver library", reason)
	}
}

func TestWindowsStaysOnSoftwareWhenNoBackendEncodes(t *testing.T) {
	host := windowsHost
	host.Nvidia = true
	env, attempts := standInDetection(host, windowsEncoderListing)
	caps := detectCapabilities(t.Context(), env, "ffmpeg.exe", true)
	if caps.Selected != HWNone {
		t.Fatalf("selected %s, want software", caps.Selected)
	}
	probed := map[HWAccel]bool{}
	for _, attempt := range *attempts {
		probed[attempt.hw] = true
	}
	if !probed[HWNVENC] || !probed[HWQSV] || probed[HWVAAPI] {
		t.Errorf("probed %v, want NVENC and Quick Sync and never VAAPI", probed)
	}
	for hw, want := range map[HWAccel]string{
		HWNVENC: "the boot probe could not encode with it",
		HWQSV:   "the boot probe could not encode with it",
		HWVAAPI: "VAAPI is a Linux interface",
	} {
		if caps.supports(hw) || !strings.Contains(caps.unavailableReason(hw), want) {
			t.Errorf("%s: supported=%v reason=%q, want unsupported because %q", hw, caps.supports(hw), caps.unavailableReason(hw), want)
		}
	}
}

func TestWindowsWithoutTheProbeOffersOnlyWhatTheDriverLibraryProves(t *testing.T) {
	env, attempts := standInDetection(windowsHost, windowsEncoderListing, "qsv=qs:hw_any")
	caps := detectCapabilities(t.Context(), env, "ffmpeg.exe", false)
	if len(*attempts) != 0 {
		t.Fatalf("the switched-off probe still encoded: %v", *attempts)
	}
	if caps.Selected != HWNone || caps.supports(HWQSV) {
		t.Errorf("selected %s with qsv supported=%v, want software, since nothing shows that an Intel GPU is there", caps.Selected, caps.supports(HWQSV))
	}
	if reason := caps.unavailableReason(HWQSV); !strings.Contains(reason, "the probe is switched off") {
		t.Errorf("Quick Sync reason = %q, want the switched-off probe named", reason)
	}

	host := windowsHost
	host.Nvidia = true
	env, _ = standInDetection(host, windowsEncoderListing)
	if caps := detectCapabilities(t.Context(), env, "ffmpeg.exe", false); caps.Selected != HWNVENC {
		t.Errorf("selected %s, want nvenc on the word of the driver library, as on Linux on the word of the device node", caps.Selected)
	}
}

func TestLinuxQuickSyncNamesItsRenderNodeAndFallsBackToVAAPIInit(t *testing.T) {
	host := gpuHost{Nodes: []RenderNode{{Path: "/dev/dri/renderD128", VendorID: vendorIntel, Driver: "i915", Openable: true}}}
	env, attempts := standInDetection(host, encoderListing, "qsv=qs@va")
	caps := detectCapabilities(t.Context(), env, "ffmpeg", true)
	if caps.Selected != HWQSV {
		t.Fatalf("selected %s, want qsv", caps.Selected)
	}
	var inits []string
	for _, attempt := range *attempts {
		if attempt.hw == HWQSV {
			inits = append(inits, attempt.init)
		}
	}
	want := []string{
		"-init_hw_device qsv=qs:hw_any,child_device=/dev/dri/renderD128 -filter_hw_device qs",
		"-init_hw_device vaapi=va:/dev/dri/renderD128 -init_hw_device qsv=qs@va -filter_hw_device qs",
	}
	if !slices.Equal(inits, want) {
		t.Errorf("Quick Sync was opened with %q, want %q", inits, want)
	}
	if reason := caps.unavailableReason(HWNVENC); reason != "" && !strings.Contains(reason, host.NvidiaAbsent) {
		t.Errorf("NVENC reason = %q", reason)
	}
}

func TestAMissingDriverLibraryCountsAsABrokenHardwarePipeline(t *testing.T) {
	for _, line := range []string{
		"[h264_nvenc @ 000001] Cannot load nvEncodeAPI64.dll",
		"[AVHWDeviceContext @ 000002] Cannot load nvcuda.dll",
		"[h264_nvenc @ 0x55] Cannot load libnvidia-encode.so.1",
	} {
		if !hardwarePipelineFailed(errors.New(line)) {
			t.Errorf("%q is not taken as a hardware failure, so the session would not fall back to software", line)
		}
	}
	if hardwarePipelineFailed(errors.New("Nothing was written into output file")) {
		t.Error("the end of a track is taken as a hardware failure")
	}
}
