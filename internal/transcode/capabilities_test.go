// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the hardware decision from ffmpeg's listings to the admin override, with device nodes set through the Capabilities fields

package transcode

import (
	"strconv"
	"strings"
	"testing"
)

// Real "ffmpeg -encoders" output, header included
const encoderListing = `Encoders:
 V..... = Video
 A..... = Audio
 ------
 V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)
 V....D h264_qsv             H.264 / AVC (Intel Quick Sync Video acceleration)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 V..... libx264              libx264 H.264 / AVC / MPEG-4 AVC
 A..... aac                  AAC (Advanced Audio Coding)
`

func TestParseCapabilityList(t *testing.T) {
	got := parseCapabilityList(encoderListing)
	want := map[string]bool{"h264_nvenc": true, "h264_qsv": true, "h264_vaapi": true, "libx264": true, "aac": true}
	for _, name := range got {
		if !want[name] {
			t.Errorf("parsed %q out of the listing, which is not an encoder name", name)
		}
		delete(want, name)
	}
	for name := range want {
		t.Errorf("encoder %q was not parsed", name)
	}
}

func TestParseCapabilityListIgnoresEmptyOutput(t *testing.T) {
	if got := parseCapabilityList(""); len(got) != 0 {
		t.Errorf("parseCapabilityList(\"\") = %v, want nothing", got)
	}
}

// Listed encoders are useless without their device node, the half that decides whether hardware is really there
func TestCapabilitiesSupports(t *testing.T) {
	cases := []struct {
		name string
		caps *Capabilities
		hw   HWAccel
		want bool
	}{
		{"qsv with an intel node", &Capabilities{Encoders: map[string]bool{"h264_qsv": true}, QSVDevice: "/dev/dri/renderD128"}, HWQSV, true},
		{"qsv without an intel node", &Capabilities{Encoders: map[string]bool{"h264_qsv": true}}, HWQSV, false},
		{"vaapi with a render node", &Capabilities{Encoders: map[string]bool{"h264_vaapi": true}, VAAPIDevice: "/dev/dri/renderD128"}, HWVAAPI, true},
		{"vaapi without its encoder", &Capabilities{Encoders: map[string]bool{}, VAAPIDevice: "/dev/dri/renderD128"}, HWVAAPI, false},
		{"software is never a hardware selection", &Capabilities{Encoders: map[string]bool{"libx264": true}}, HWNone, false},
		{"nil capabilities", nil, HWNVENC, false},
	}
	for _, tc := range cases {
		if got := tc.caps.supports(tc.hw); got != tc.want {
			t.Errorf("%s: supports(%s) = %v, want %v", tc.name, tc.hw, got, tc.want)
		}
	}
}

// The admin override may only pick hardware the host can run, or a bad setting breaks every playback until changed back
func TestForcedSelection(t *testing.T) {
	caps := &Capabilities{Encoders: map[string]bool{"h264_qsv": true, "h264_vaapi": true}, VAAPIDevice: "/dev/dri/renderD128", QSVDevice: "/dev/dri/renderD128"}
	cases := []struct {
		pref string
		want HWAccel
		ok   bool
	}{
		{"qsv", HWQSV, true},
		{"vaapi", HWVAAPI, true},
		{"nvenc", HWNone, false},
		{"software", HWNone, false},
		{"", HWNone, false},
		{"nonsense", HWNone, false},
	}
	for _, tc := range cases {
		got, ok := forcedSelection(caps, tc.pref)
		if got != tc.want || ok != tc.ok {
			t.Errorf("forcedSelection(%q) = %s,%v, want %s,%v", tc.pref, got, ok, tc.want, tc.ok)
		}
	}
}

func TestH264Encoder(t *testing.T) {
	cases := map[HWAccel]string{
		HWNVENC: "h264_nvenc",
		HWQSV:   "h264_qsv",
		HWVAAPI: "h264_vaapi",
		HWNone:  "libx264",
	}
	for hw, want := range cases {
		if got := h264Encoder(hw); got != want {
			t.Errorf("h264Encoder(%s) = %q, want %q", hw, got, want)
		}
	}
}

// Admins read the summary in the log and the settings panel, so backends must differ and VAAPI must name its device
func TestCapabilitiesSummary(t *testing.T) {
	seen := map[string]bool{}
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI, HWNone} {
		summary := (&Capabilities{Selected: hw, VAAPIDevice: "/dev/dri/renderD128"}).Summary()
		if summary == "" || seen[summary] {
			t.Errorf("%s produced a duplicate or empty summary %q", hw, summary)
		}
		seen[summary] = true
	}
	vaapi := (&Capabilities{Selected: HWVAAPI, VAAPIDevice: "/dev/dri/renderD129"}).Summary()
	if !strings.Contains(vaapi, "/dev/dri/renderD129") {
		t.Errorf("the VAAPI summary %q does not name its device", vaapi)
	}
}

func TestHasFilter(t *testing.T) {
	caps := &Capabilities{Filters: map[string]bool{"tonemap_cuda": true}}
	if !caps.hasFilter("tonemap_cuda") {
		t.Error("a present filter was reported missing")
	}
	if caps.hasFilter("scale_npp") {
		t.Error("an absent filter was reported present")
	}
	var nilCaps *Capabilities
	if nilCaps.hasFilter("tonemap_cuda") {
		t.Error("nil capabilities claimed to have a filter")
	}
}

func TestParseNvidiaGPUStats(t *testing.T) {
	value := func(n *int) string {
		if n == nil {
			return "unset"
		}
		return strconv.Itoa(*n)
	}
	cases := []struct {
		name string
		out  string
		ok   bool
		want [6]string
	}{
		{"decimal temperature rounds to whole degrees", "Tesla T4, 0, 0, 0, 47.22, 0, 15360\n", true, [6]string{"0", "0", "0", "47", "0", "15360"}},
		{"integer readings pass through", "NVIDIA GeForce RTX 3060, 12, 30, 8, 61, 2048, 12288", true, [6]string{"12", "30", "8", "61", "2048", "12288"}},
		{"reading the card lacks stays unset", "Tesla P4, 3, [N/A], [N/A], 40, 512, 7680", true, [6]string{"3", "unset", "unset", "40", "512", "7680"}},
		{"only the first card is read", "Tesla T4, 5, 0, 0, 44, 10, 15360\nTesla T4, 90, 0, 0, 70, 10, 15360", true, [6]string{"5", "0", "0", "44", "10", "15360"}},
		{"short line is rejected", "Tesla T4, 0, 0", false, [6]string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseNvidiaGPUStats(c.out)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if !ok {
				return
			}
			have := [6]string{value(got.GPUUtil), value(got.EncoderUtil), value(got.DecoderUtil), value(got.TempC), value(got.MemUsedMB), value(got.MemTotalMB)}
			if have != c.want {
				t.Fatalf("readings = %v, want %v", have, c.want)
			}
		})
	}
}
