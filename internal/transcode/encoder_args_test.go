// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the ffmpeg arguments of each hardware and HDR combination

package transcode

import (
	"slices"
	"strings"
	"testing"
)

func joined(args []string) string {
	return strings.Join(args, " ")
}

func caps(selected HWAccel, filters ...string) *Capabilities {
	c := &Capabilities{
		Selected:    selected,
		Filters:     map[string]bool{},
		VAAPIDevice: "/dev/dri/renderD128",
		QSVDevice:   "/dev/dri/renderD128",
		// What the boot probe would have stored after a working encode
		Probe: map[HWAccel]ProbeResult{
			HWQSV: {OK: true,
				InitArgs: []string{"-init_hw_device", "qsv=qs:hw_any,child_device=/dev/dri/renderD128", "-filter_hw_device", "qs"},
				EncArgs:  []string{"-preset", "veryfast", "-profile:v", "high"}},
			HWVAAPI: {OK: true,
				InitArgs: []string{"-init_hw_device", "vaapi=va:/dev/dri/renderD128", "-filter_hw_device", "va"},
				EncArgs:  []string{"-profile:v", "high", "-rc_mode", "VBR"}},
		},
	}
	for _, f := range filters {
		c.Filters[f] = true
	}
	return c
}

var (
	sdrSource         = hdrInfo{}
	taggedPQSource    = hdrInfo{Transfer: "smpte2084", PeakNits: 4000}
	untaggedPQSource  = hdrInfo{Transfer: "smpte2084"}
	untaggedHLGSource = hdrInfo{Transfer: "arib-std-b67"}
)

func TestVideoEncodeArgsMatrix(t *testing.T) {
	cases := []struct {
		name        string
		caps        *Capabilities
		useHW       bool
		hdr         hdrInfo
		wantEncoder string
		wantInput   string
		wantFilter  string
	}{
		{"nvenc sdr scales on the gpu", caps(HWNVENC), true, sdrSource, "h264_nvenc", "-hwaccel cuda", "scale_cuda=-2:720:format=yuv420p"},
		{"nvenc hdr with the cuda tonemap stays on the gpu", caps(HWNVENC, "tonemap_cuda"), true, taggedPQSource, "h264_nvenc", "-hwaccel cuda", "tonemap_cuda"},
		{"nvenc hdr without the filter downloads and tonemaps on the cpu", caps(HWNVENC), true, taggedPQSource, "h264_nvenc", "-hwaccel cuda", "hwdownload,format=p010le,zscale"},
		{"qsv sdr creates its device and scales on the gpu", caps(HWQSV, "scale_qsv"), true, sdrSource, "h264_qsv", "-init_hw_device qsv=qs:hw_any,child_device=/dev/dri/renderD128", "scale_qsv=-2:720"},
		{"qsv without the hardware scaler uploads instead", caps(HWQSV), true, sdrSource, "h264_qsv", "-init_hw_device qsv", "hwupload=extra_hw_frames=16"},
		{"qsv hdr tonemaps on the cpu and still encodes on the gpu", caps(HWQSV, "scale_qsv"), true, taggedPQSource, "h264_qsv", "-init_hw_device qsv", "zscale"},
		{"vaapi sdr creates its device and scales on the gpu", caps(HWVAAPI, "scale_vaapi"), true, sdrSource, "h264_vaapi", "-init_hw_device vaapi=va:/dev/dri/renderD128", "scale_vaapi=-2:720:format=nv12"},
		{"vaapi hdr tonemaps on the cpu and still encodes on the gpu", caps(HWVAAPI, "scale_vaapi"), true, taggedPQSource, "h264_vaapi", "-init_hw_device vaapi", "zscale"},
		{"software sdr", caps(HWNone), false, sdrSource, "libx264", "", "scale=-2:720"},
		{"software hdr tonemaps", caps(HWNone), false, taggedPQSource, "libx264", "", "zscale"},
		{"hardware available but not requested", caps(HWNVENC), false, sdrSource, "libx264", "", "scale=-2:720"},
	}
	for _, c := range cases {
		inputArgs, outputArgs := videoEncodeArgs(c.caps, "veryfast", 720, 3000, c.useHW, c.hdr, nil, "")
		out := joined(outputArgs)
		if !strings.Contains(out, "-c:v "+c.wantEncoder) {
			t.Errorf("%s: encoder args are %q, want %s", c.name, out, c.wantEncoder)
		}
		if !strings.Contains(out, c.wantFilter) {
			t.Errorf("%s: filter chain is %q, want it to contain %s", c.name, out, c.wantFilter)
		}
		in := joined(inputArgs)
		if c.wantInput == "" {
			if in != "" {
				t.Errorf("%s: input args are %q, want none", c.name, in)
			}
		} else if !strings.Contains(in, c.wantInput) {
			t.Errorf("%s: input args are %q, want %s", c.name, in, c.wantInput)
		}
	}
}

func TestVideoEncodeArgsBitrateDerivation(t *testing.T) {
	_, outputArgs := videoEncodeArgs(caps(HWNone), "veryfast", 720, 3000, false, sdrSource, nil, "")
	out := joined(outputArgs)
	for _, want := range []string{"-b:v 3000k", "-maxrate 4500k", "-bufsize 6000k"} {
		if !strings.Contains(out, want) {
			t.Errorf("args %q are missing %s", out, want)
		}
	}
}

func TestVideoHLSWriterArgs(t *testing.T) {
	args := videoHLSWriterArgs(caps(HWNone), "veryfast", "/media/in.mkv", "/out", Variant{Height: 720, BitrateKbps: 3000}, 4, 23.976, 5, 2, false, sdrSource, nil)
	out := joined(args)

	// The throttle writes p and u to stdin, so this writer must never take -nostdin
	if slices.Contains(args, "-nostdin") {
		t.Error("the HLS writer must not disable stdin, the throttle pauses through it")
	}
	for _, want := range []string{
		"-g 96", "-keyint_min 96", "-force_key_frames expr:gte(t,n_forced*4.000)",
		"-start_number 5", "-ss 20.000", "-hls_time 4.000", "-f hls",
		"-avoid_negative_ts disabled", "-hls_segment_options avoid_negative_ts=disabled",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("writer args are missing %s: %s", want, out)
		}
	}
}

func TestASeekToTheStartIsLeftOutOfEveryBuilder(t *testing.T) {
	v := Variant{Height: 720, BitrateKbps: 3000}
	cases := []struct {
		name  string
		first []string
		later []string
	}{
		{"hls writer",
			videoHLSWriterArgs(caps(HWNVENC), "veryfast", "/media/in.avi", "/out", v, 4, 25, 0, 2, true, sdrSource, nil),
			videoHLSWriterArgs(caps(HWNVENC), "veryfast", "/media/in.avi", "/out", v, 4, 25, 5, 2, true, sdrSource, nil)},
		{"one-shot segment",
			oneShotVideoSegmentArgs(caps(HWNVENC), "veryfast", "/media/in.avi", "/out/seg-0.ts", v, 0, 4, 4, 25, 2, true, sdrSource, nil),
			oneShotVideoSegmentArgs(caps(HWNVENC), "veryfast", "/media/in.avi", "/out/seg-5.ts", v, 20, 24, 4, 25, 2, true, sdrSource, nil)},
		{"remux writer",
			videoHLSRemuxArgs("/media/in.mkv", "/out", 0, 0),
			videoHLSRemuxArgs("/media/in.mkv", "/out", 12, 3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if slices.Contains(tc.first, "-ss") {
				t.Errorf("the first segment carries a seek: %s", joined(tc.first))
			}
			if !slices.Contains(tc.first, "-copyts") {
				t.Errorf("dropping the seek also dropped the timestamp rule: %s", joined(tc.first))
			}
			if i := slices.Index(tc.later, "-ss"); i < 0 || tc.later[i+1] == "0.000" {
				t.Errorf("a later segment lost its seek: %s", joined(tc.later))
			}
		})
	}
}

func TestVideoThreadLimitAppliesBeforeAndAfterTheInput(t *testing.T) {
	v := Variant{Height: 1080, BitrateKbps: 6000}
	for _, args := range [][]string{
		videoHLSWriterArgs(caps(HWNone), "veryfast", "input", "output", v, 2, 25, 0, 2, false, sdrSource, nil),
		oneShotVideoSegmentArgs(caps(HWNone), "veryfast", "input", "output", v, 0, 2, 2, 25, 2, false, sdrSource, nil),
	} {
		input := slices.Index(args, "-i")
		for _, side := range [][]string{args[:input], args[input+2:]} {
			i := slices.Index(side, "-threads")
			if i < 0 || i+1 >= len(side) || side[i+1] != "2" {
				t.Fatalf("decoder or encoder has no thread bound: %v", args)
			}
		}
	}
}

func TestVideoHLSRemuxArgsCopyWithoutSegmentTime(t *testing.T) {
	args := videoHLSRemuxArgs("/media/in.mkv", "/out", 12, 3)
	out := joined(args)
	if !strings.Contains(out, "-c:v copy") {
		t.Errorf("the remux writer must copy the video: %s", out)
	}
	if !strings.Contains(out, "-hls_time 0") {
		t.Errorf("the remux writer must not set a segment time: %s", out)
	}
	if strings.Contains(out, "libx264") || strings.Contains(out, "-b:v") {
		t.Errorf("the remux writer must not carry encode flags: %s", out)
	}
}

func TestOneShotVideoSegmentArgs(t *testing.T) {
	args := oneShotVideoSegmentArgs(caps(HWNone), "veryfast", "/media/in.mkv", "/out/seg-5.ts", Variant{Height: 720, BitrateKbps: 3000}, 20, 24, 4, 23.976, 2, false, sdrSource, nil)
	out := joined(args)
	if !slices.Contains(args, "-nostdin") {
		t.Error("a one-shot never reads stdin, so it must disable it")
	}
	for _, want := range []string{"-to 24.000", "-f mpegts", "/out/seg-5.ts", "-g 96", "-keyint_min 96", "-avoid_negative_ts disabled"} {
		if !strings.Contains(out, want) {
			t.Errorf("one-shot args are missing %s: %s", want, out)
		}
	}
}

// One-shot and writer must land on the same GOP, or a segment from each would cut differently
func TestOneShotAndWriterAgreeOnGOP(t *testing.T) {
	v := Variant{Height: 720, BitrateKbps: 3000}
	writer := joined(videoHLSWriterArgs(caps(HWNone), "veryfast", "/in.mkv", "/out", v, 4, 25, 0, 2, false, sdrSource, nil))
	oneShot := joined(oneShotVideoSegmentArgs(caps(HWNone), "veryfast", "/in.mkv", "/out/seg-0.ts", v, 0, 4, 4, 25, 2, false, sdrSource, nil))
	for _, want := range []string{"-g 100", "-keyint_min 100", "-force_key_frames expr:gte(t,n_forced*4.000)"} {
		if !strings.Contains(writer, want) || !strings.Contains(oneShot, want) {
			t.Errorf("the writer and the one-shot disagree on %s", want)
		}
	}
}

func TestGOPNeverDropsBelowOne(t *testing.T) {
	args := joined(videoHLSWriterArgs(caps(HWNone), "veryfast", "/in.mkv", "/out", Variant{Height: 360, BitrateKbps: 800}, 0.01, 1, 0, 1, false, sdrSource, nil))
	if !strings.Contains(args, "-g 1") {
		t.Errorf("a sub-frame segment must still ask for one keyframe: %s", args)
	}
}

func TestTonemapChains(t *testing.T) {
	cpu := tonemapChain(1080, taggedPQSource)
	for _, want := range []string{"zscale=w=-2:h=1080", "tonemap=tonemap=hable", "format=yuv420p"} {
		if !strings.Contains(cpu, want) {
			t.Errorf("the cpu tonemap chain is missing %s: %s", want, cpu)
		}
	}
	gpu := cudaTonemapChain(1080, taggedPQSource)
	for _, want := range []string{"scale_cuda=-2:1080", "tonemap_cuda=tonemap=hable"} {
		if !strings.Contains(gpu, want) {
			t.Errorf("the cuda tonemap chain is missing %s: %s", want, gpu)
		}
	}
}

func TestIsHDR(t *testing.T) {
	cases := []struct {
		transfer string
		want     bool
	}{
		{"smpte2084", true},
		{"arib-std-b67", true},
		{"bt709", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isHDR(c.transfer); got != c.want {
			t.Errorf("isHDR(%q) = %v, want %v", c.transfer, got, c.want)
		}
	}
}

// NVENC is the one hardware path known to work on real hardware, so its arguments are compared whole
func TestNVENCArgsAreUnchanged(t *testing.T) {
	inputArgs, outputArgs := videoEncodeArgs(caps(HWNVENC), "veryfast", 720, 3000, true, sdrSource, nil, "")
	wantInput := []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
	wantOutput := []string{
		"-vf", "scale_cuda=-2:720:format=yuv420p",
		"-c:v", "h264_nvenc",
		"-preset", "p4",
		"-profile:v", "high",
		"-forced-idr", "1", "-no-scenecut", "1", "-bf", "2", "-b_ref_mode", "0",
		"-b:v", "3000k", "-maxrate", "4500k", "-bufsize", "6000k",
	}
	if joined(inputArgs) != joined(wantInput) {
		t.Errorf("nvenc input args drifted to %q, want %q", joined(inputArgs), joined(wantInput))
	}
	if joined(outputArgs) != joined(wantOutput) {
		t.Errorf("nvenc output args drifted to %q, want %q", joined(outputArgs), joined(wantOutput))
	}
}

// ffmpeg rejects unknown private options, so an x264-only flag on a hardware encoder breaks every session on that backend
func TestNoX264OptionsOnHardwareBranches(t *testing.T) {
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		for _, hdr := range []hdrInfo{sdrSource, taggedPQSource} {
			_, outputArgs := videoEncodeArgs(caps(hw, "scale_qsv", "scale_vaapi", "tonemap_cuda"), "veryfast", 720, 3000, true, hdr, nil, "")
			out := joined(outputArgs)
			if !strings.Contains(out, "-c:v libx264") {
				for _, flag := range []string{"-sc_threshold", "-x264-params"} {
					if strings.Contains(out, flag) {
						t.Errorf("%s hdr=%v carries the libx264-only flag %s: %q", hw, hdr, flag, out)
					}
				}
			}
		}
	}
}

// Forced keyframes that are not IDRs leave references behind them, which shows as blocks and trails
func TestEveryEncoderPathPinsTheGOP(t *testing.T) {
	cases := []struct {
		name  string
		caps  *Capabilities
		useHW bool
		want  []string
		never []string
	}{
		{"nvenc", caps(HWNVENC), true,
			[]string{"-forced-idr 1", "-no-scenecut 1", "-bf 2", "-b_ref_mode 0"},
			[]string{"-forced_idr", "-adaptive_i", "+cgop"}},
		{"qsv", caps(HWQSV, "scale_qsv"), true,
			[]string{"-forced_idr 1", "-adaptive_i 0", "-flags +cgop", "-bf 2"},
			[]string{"-forced-idr", "-no-scenecut", "-b_ref_mode"}},
		{"vaapi", caps(HWVAAPI, "scale_vaapi"), true,
			[]string{"-flags +cgop", "-bf 2"},
			[]string{"-forced-idr", "-forced_idr", "-adaptive_i", "-no-scenecut", "-b_ref_mode"}},
		{"software", caps(HWNone), false,
			[]string{"-sc_threshold 0", "-flags +cgop", "-bf 2"},
			[]string{"-forced-idr", "-forced_idr", "-adaptive_i", "-no-scenecut", "-b_ref_mode"}},
	}
	for _, c := range cases {
		_, outputArgs := videoEncodeArgs(c.caps, "veryfast", 720, 3000, c.useHW, sdrSource, nil, "")
		out := " " + joined(outputArgs) + " "
		for _, want := range c.want {
			if !strings.Contains(out, " "+want+" ") {
				t.Errorf("%s: args %q lack %s", c.name, out, want)
			}
		}
		for _, never := range c.never {
			if strings.Contains(out, never) {
				t.Errorf("%s: args %q carry the foreign flag %s", c.name, out, never)
			}
		}
	}
}

// The probe must exercise the flags the builder adds, or the boot encode proves a command the writers never run
func TestHardwareGOPArgsCoverEveryProbedBackend(t *testing.T) {
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		if len(hwGOPArgs(hw)) == 0 {
			t.Errorf("%s has no GOP flags", hw)
		}
	}
	if hwGOPArgs(HWNone) != nil {
		t.Error("software takes its GOP flags from x264Args, not from the hardware table")
	}
}

// Measured on a T4, only the cuda value changes the picture, since the cpu chain already lands on 1000 nits
func TestTonemapPeakOverride(t *testing.T) {
	cases := []struct {
		name    string
		hdr     hdrInfo
		wantCPU string
		wantGPU string
	}{
		{"tagged pq lets the filters read the frame", taggedPQSource, "", ""},
		{"untagged pq is pinned to 1000 nits", untaggedPQSource, ":peak=10", ":peak=100"},
		{"untagged hlg already defaults to 1000 nits", untaggedHLGSource, "", ""},
	}
	for _, c := range cases {
		cpu := tonemapChain(1080, c.hdr)
		gpu := cudaTonemapChain(1080, c.hdr)
		if c.wantCPU == "" {
			if strings.Contains(cpu, ":peak=") {
				t.Errorf("%s: cpu chain carries a peak override: %s", c.name, cpu)
			}
		} else if !strings.Contains(cpu, c.wantCPU) {
			t.Errorf("%s: cpu chain is %s, want it to contain %s", c.name, cpu, c.wantCPU)
		}
		if c.wantGPU == "" {
			if strings.Contains(gpu, ":peak=") {
				t.Errorf("%s: cuda chain carries a peak override: %s", c.name, gpu)
			}
		} else if !strings.Contains(gpu, c.wantGPU) {
			t.Errorf("%s: cuda chain is %s, want it to contain %s", c.name, gpu, c.wantGPU)
		}
	}
}

// tonemap reports its peak in multiples of reference white, so raising npl to the real peak applies it twice and darkens the output
func TestTonemapChainKeepsReferenceWhiteNPL(t *testing.T) {
	for _, hdr := range []hdrInfo{taggedPQSource, untaggedPQSource, untaggedHLGSource} {
		if chain := tonemapChain(1080, hdr); !strings.Contains(chain, "npl=100") {
			t.Errorf("the cpu tonemap chain for %+v lost npl=100: %s", hdr, chain)
		}
	}
}

func TestHDRFromStream(t *testing.T) {
	cases := []struct {
		name string
		in   *Stream
		want hdrInfo
	}{
		{"no stream", nil, hdrInfo{}},
		{"sdr", &Stream{ColorTransfer: "bt709", HDRPeakNits: 400}, hdrInfo{}},
		{"tagged pq", &Stream{ColorTransfer: "smpte2084", HDRPeakNits: 4000}, taggedPQSource},
		{"untagged pq", &Stream{ColorTransfer: "smpte2084"}, untaggedPQSource},
		{"hlg", &Stream{ColorTransfer: "arib-std-b67"}, untaggedHLGSource},
	}
	for _, c := range cases {
		if got := hdrFromStream(c.in); got != c.want {
			t.Errorf("%s: hdrFromStream = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Subtitle composition follows video processing and uses the output geometry
func TestBurnInFilterGraph(t *testing.T) {
	burn := &burnIn{StreamIndex: 3}
	_, outputArgs := videoEncodeArgs(caps(HWNone), "veryfast", 720, 3000, false, sdrSource, burn, "")
	out := joined(outputArgs)
	if strings.Contains(out, "-vf ") {
		t.Errorf("burn-in still uses a simple filter chain: %q", out)
	}
	for _, want := range []string{"-filter_complex", "[0:v:0]scale=-2:720", "scale=w=rw:h=rh", "[bv][sub]overlay", "[vout]"} {
		if !strings.Contains(out, want) {
			t.Errorf("burn-in graph is missing %s: %q", want, out)
		}
	}
	if !strings.Contains(joined(videoMapArgs(burn)), "-map [vout]") {
		t.Error("burn-in must map the graph output rather than the raw video stream")
	}
	if !strings.Contains(joined(videoMapArgs(nil)), "-map 0:v:0") {
		t.Error("a plain encode must keep mapping the raw video stream")
	}
}

// An unprobed subtitle graph stays on the CPU even when a hardware encoder is selected
func TestBurnInRequiresAProvenHardwareGraph(t *testing.T) {
	for _, hw := range []HWAccel{HWNVENC, HWQSV, HWVAAPI} {
		c := caps(hw, "scale_qsv", "scale_vaapi", "tonemap_cuda")
		inputArgs, outputArgs := videoEncodeArgs(c, "veryfast", 720, 3000, true, taggedPQSource, &burnIn{StreamIndex: 2}, "")
		out, in := joined(outputArgs), joined(inputArgs)
		if !strings.Contains(out, "-c:v libx264") {
			t.Errorf("%s burn-in did not fall back to libx264: %q", hw, out)
		}
		for _, banned := range []string{"-hwaccel", "-init_hw_device", "scale_cuda", "scale_qsv", "scale_vaapi", "tonemap_cuda"} {
			if strings.Contains(out+" "+in, banned) {
				t.Errorf("%s burn-in still carries the hardware option %s: %q %q", hw, banned, in, out)
			}
		}
	}
}

// HDR video is tone-mapped before subtitle composition
func TestBurnInKeepsTonemapping(t *testing.T) {
	_, outputArgs := videoEncodeArgs(caps(HWNone), "veryfast", 720, 3000, false, taggedPQSource, &burnIn{StreamIndex: 1}, "")
	out := joined(outputArgs)
	if !strings.Contains(out, "[bv][sub]overlay") || !strings.Contains(out, "zscale") {
		t.Errorf("burn-in lost the tonemap chain: %q", out)
	}
}

// Burn-in writers must not ask for hardware filter threads, since the encode they build is software
func TestBurnInWriterUsesSoftwareThreadCount(t *testing.T) {
	v := Variant{Height: 720, BitrateKbps: 3000}
	plain := joined(videoHLSWriterArgs(caps(HWNVENC), "veryfast", "/in.mkv", "/out", v, 4, 25, 0, 8, true, sdrSource, nil))
	burned := joined(videoHLSWriterArgs(caps(HWNVENC), "veryfast", "/in.mkv", "/out", v, 4, 25, 0, 8, true, sdrSource, &burnIn{StreamIndex: 2}))
	if !strings.Contains(plain, "-filter_threads 1") {
		t.Errorf("hardware writer should use one filter thread: %q", plain)
	}
	if strings.Contains(burned, "-filter_threads 1") {
		t.Errorf("burn-in writer still uses the hardware filter thread count: %q", burned)
	}
}

func TestIsBitmapSubtitle(t *testing.T) {
	for _, codec := range []string{"hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle", "xsub", "HDMV_PGS_SUBTITLE"} {
		if !IsBitmapSubtitle(codec) {
			t.Errorf("IsBitmapSubtitle(%q) = false, want true", codec)
		}
	}
	for _, codec := range []string{"subrip", "ass", "ssa", "mov_text", "webvtt", "eia_608", ""} {
		if IsBitmapSubtitle(codec) {
			t.Errorf("IsBitmapSubtitle(%q) = true, want false", codec)
		}
		if isTextSubtitle(codec) == IsBitmapSubtitle(codec) && codec != "" {
			t.Errorf("%q is classified as both or neither", codec)
		}
	}
}

// Blu-ray and DVD rips carry bitmap subtitles, offered with BurnIn so the player has them painted in instead of asking for WebVTT
func TestEmbeddedSubtitleRenditionsOfferBitmapForBurnIn(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 2, CodecType: "subtitle", CodecName: "subrip", Language: "eng"},
		{Index: 3, CodecType: "subtitle", CodecName: "hdmv_pgs_subtitle", Language: "ger"},
	}}
	subs := embeddedSubtitleRenditions(info)
	if len(subs) != 2 {
		t.Fatalf("got %d renditions, want the text and the bitmap track: %+v", len(subs), subs)
	}
	if subs[0].BurnIn || subs[0].StreamIndex != 2 {
		t.Errorf("text track should not be burned in: %+v", subs[0])
	}
	if !subs[1].BurnIn || subs[1].StreamIndex != 3 {
		t.Errorf("bitmap track should be flagged for burn-in: %+v", subs[1])
	}
}

// Wrong or stale indexes must degrade to normal playback rather than break every segment
func TestBurnInForRejectsUnusableIndexes(t *testing.T) {
	info := &MediaInfo{Streams: []Stream{
		{Index: 0, CodecType: "video", CodecName: "h264"},
		{Index: 2, CodecType: "subtitle", CodecName: "subrip"},
		{Index: 3, CodecType: "subtitle", CodecName: "dvd_subtitle"},
	}}
	idx := func(i int) *int { return &i }
	cases := []struct {
		name string
		in   *int
		want *burnIn
	}{
		{"no request", nil, nil},
		{"text track", idx(2), nil},
		{"missing stream", idx(9), nil},
		{"bitmap track", idx(3), &burnIn{StreamIndex: 3}},
	}
	for _, c := range cases {
		got := burnInFor(info, c.in)
		switch {
		case c.want == nil && got != nil:
			t.Errorf("%s: got %+v, want nil", c.name, got)
		case c.want != nil && (got == nil || *got != *c.want):
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Both launch paths build the same graph, and mapping the raw video stream makes ffmpeg reject the whole graph
func TestBurnInMapsTheGraphOutputOnEveryLaunchPath(t *testing.T) {
	v := Variant{Height: 720, BitrateKbps: 3000}
	burn := &burnIn{StreamIndex: 3}
	paths := map[string]string{
		"writer":  joined(videoHLSWriterArgs(caps(HWNone), "veryfast", "/in.mkv", "/out", v, 4, 25, 0, 4, false, sdrSource, burn)),
		"oneshot": joined(oneShotVideoSegmentArgs(caps(HWNone), "veryfast", "/in.mkv", "/out/seg-8.ts", v, 32, 36, 4, 25, 4, false, sdrSource, burn)),
	}
	for name, args := range paths {
		if strings.Contains(args, "-map 0:v:0") {
			t.Errorf("%s still maps the raw video stream alongside a filter graph: %q", name, args)
		}
		if !strings.Contains(args, "-map [vout]") {
			t.Errorf("%s does not map the graph output: %q", name, args)
		}
		if !strings.Contains(args, "[bv][sub]overlay") {
			t.Errorf("%s is missing the overlay graph: %q", name, args)
		}
	}
	plain := joined(oneShotVideoSegmentArgs(caps(HWNone), "veryfast", "/in.mkv", "/out/seg-8.ts", v, 32, 36, 4, 25, 4, false, sdrSource, nil))
	if !strings.Contains(plain, "-map 0:v:0") || strings.Contains(plain, "-map [vout]") {
		t.Errorf("a plain one-shot should map the video stream directly: %q", plain)
	}
}

func videoHLSWriterArgs(caps *Capabilities, preset, inputPath, outDir string, v Variant, seg, fps float64, launchSeg, threads int, useHW bool, hdr hdrInfo, burn *burnIn) []string {
	plan := planVideoEncode(caps, preset, v.Height, v.BitrateKbps, useHW, hdr, burn, "")
	return plan.hlsArgs(inputPath, outDir, seg, fps, launchSeg, threads)
}

func oneShotVideoSegmentArgs(caps *Capabilities, preset, inputPath, outPath string, v Variant, start, end, seg, fps float64, threads int, useHW bool, hdr hdrInfo, burn *burnIn) []string {
	plan := planVideoEncode(caps, preset, v.Height, v.BitrateKbps, useHW, hdr, burn, "")
	return plan.segmentArgs(inputPath, outPath, start, end, seg, fps, threads)
}
