// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Every ffmpeg argument list the package builds, for HLS writers, one-shot landing segments and subtitle extraction

package transcode

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// Remux passes "0" for hlsTime so ffmpeg cuts on the source keyframes instead of imposing its own grid
func hlsMuxerArgs(outDir, hlsTime string, launchSeg int) []string {
	return []string{
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "hls",
		"-hls_time", hlsTime,
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "mpegts",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_list_size", "0",
		// The segment muxer shifts on its own, so the exact-timestamp rule is repeated for it
		"-hls_segment_options", "avoid_negative_ts=disabled",
		"-start_number", strconv.Itoa(launchSeg),
		"-hls_segment_filename", filepath.Join(outDir, "seg-%d.ts"),
		filepath.Join(outDir, "live.m3u8"),
	}
}

// Each rendition is its own ffmpeg, so letting one shift up by the B-frame delay on a negative first dts desyncs it
var exactTimestampArgs = []string{"-avoid_negative_ts", "disabled"}

// Forced keyframe on every boundary is what makes a segment independently decodable
func gopArgs(fps, seg float64) []string {
	gop := max(int(math.Round(fps*seg)), 1)
	return []string{
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%s)", ftoa(seg)),
		"-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop),
	}
}

// Seeking to zero is left out, since a container that cannot land on zero starts on a non-keyframe the CUDA scaler cannot bind
func seekArgs(start float64) []string {
	if start <= 0 {
		return []string{"-copyts"}
	}
	return []string{"-copyts", "-ss", ftoa(start)}
}

func (p videoEncodePlan) hlsArgs(inputPath, outDir string, seg, fps float64, launchSeg, threads int) []string {
	start := float64(launchSeg) * seg
	args := p.commandArgs(threads)
	args = append(args, p.input...)
	args = append(args, "-threads", strconv.Itoa(threads))
	args = append(args, seekArgs(start)...)
	args = append(args, "-i", inputPath)
	args = append(args, videoMapArgs(p.burn)...)
	args = append(args, p.output...)
	args = append(args, "-threads", strconv.Itoa(threads))
	args = append(args, gopArgs(fps, seg)...)
	args = append(args, exactTimestampArgs...)
	args = append(args, hlsMuxerArgs(outDir, ftoa(seg), launchSeg)...)
	return args
}

func videoHLSRemuxArgs(inputPath, outDir string, start float64, launchSeg int) []string {
	args := ffmpegrun.QuietArgs("-y")
	args = append(args, seekArgs(start)...)
	args = append(args, "-i", inputPath, "-map", "0:v:0", "-an", "-c:v", "copy")
	args = append(args, exactTimestampArgs...)
	return append(args, hlsMuxerArgs(outDir, "0", launchSeg)...)
}

// The range runs from start up to but not including end
func (p videoEncodePlan) segmentArgs(inputPath, outPath string, start, end, seg, fps float64, threads int) []string {
	args := append([]string{"-nostdin"}, p.commandArgs(threads)...)
	args = append(args, p.input...)
	args = append(args, "-threads", strconv.Itoa(threads))
	args = append(args, seekArgs(start)...)
	args = append(args, "-i", inputPath, "-to", ftoa(end))
	args = append(args, videoMapArgs(p.burn)...)
	args = append(args, p.output...)
	args = append(args, "-threads", strconv.Itoa(threads))
	args = append(args, gopArgs(fps, seg)...)
	args = append(args, exactTimestampArgs...)
	args = append(args,
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "mpegts", outPath,
	)
	return args
}

// 1024 samples at the 48 kHz every rendition uses, and every packet is stamped that much earlier than its audio
const aacPrimingSeconds = 1024.0 / 48000

// The seek of an encode skips the priming so the first packet lands exactly on the segment start
func audioHLSWriterArgs(inputPath, outDir string, a AudioRendition, seg float64, launchSeg, threads int) []string {
	start := float64(launchSeg) * seg
	// Copies keep every packet from the seek point of the container unless told to drop what lies before the start
	codec := []string{"-c:a", "copy", "-copypriorss", "0"}
	if a.Codec == "" {
		start += aacPrimingSeconds
		codec = audioEncodeArgs(a.BitrateKbps, a.Channels)
	}

	args := ffmpegrun.QuietArgs("-filter_threads", "1", "-y",
		"-copyts", "-ss", strconv.FormatFloat(start, 'f', 6, 64), "-i", inputPath,
		"-map", fmt.Sprintf("0:%d", a.StreamIndex), "-vn",
	)
	args = append(args, codec...)
	args = append(args, "-threads", strconv.Itoa(threads))
	args = append(args, exactTimestampArgs...)
	args = append(args, hlsMuxerArgs(outDir, ftoa(seg), launchSeg)...)
	return args
}

// Empty Transfer means SDR, and PeakNits is 0 when the source carries no luminance metadata
type hdrInfo struct {
	Transfer string
	PeakNits float64
}

func hdrFromStream(v *Stream) hdrInfo {
	if v == nil || !isHDR(v.ColorTransfer) {
		return hdrInfo{}
	}
	return hdrInfo{Transfer: v.ColorTransfer, PeakNits: v.HDRPeakNits}
}

func (h hdrInfo) active() bool { return h.Transfer != "" }

// StreamIndex is the absolute source index, which is what a filter graph label needs
type burnIn struct {
	StreamIndex int
	Matrix      string
	Range       string
}

// Scale and tone-map the video first, then fit the subtitle canvas to its exact geometry
func burnFilterComplex(chain string, b burnIn) string {
	return subtitleComposite(chain+",format=yuv420p", b, false)
}

func subtitleComposite(chain string, b burnIn, cuda bool) string {
	upload, overlay := "", "overlay=eof_action=pass:format=yuv420"
	if cuda {
		upload, overlay = ",hwupload", "overlay_cuda=eof_action=pass"
	}
	matrix, colorRange := b.Matrix, b.Range
	if matrix == "" {
		matrix = "bt601"
	}
	if colorRange == "" {
		colorRange = "tv"
	}
	space := matrix
	switch space {
	case "bt601", "smpte170m":
		// scale labels these identical matrix coefficients as bt470bg
		space = "bt470bg"
	case "bt2020":
		space = "bt2020nc"
	}
	chain += ",setparams=colorspace=" + space + ":range=" + colorRange
	return fmt.Sprintf("[0:v:0]%s,split[bv][ref];[0:%d][ref]scale=w=rw:h=rh:flags=bilinear:out_color_matrix=%s:out_range=%s,format=yuva420p%s[sub];[bv][sub]%s[vout]",
		chain, b.StreamIndex, matrix, colorRange, upload, overlay)
}

// The launchers use this same decision for arguments, retries and pace accounting
type videoEncodePlan struct {
	input, output []string
	hardware      bool
	upload        string
	burn          *burnIn
}

var deepPixFmtRe = regexp.MustCompile(`p0?1[0246]`)

// Pixel format a software decoder hands to the GPU
func uploadFormat(v *Stream) string {
	if v != nil && deepPixFmtRe.MatchString(v.PixFmt) {
		return "p010le"
	}
	return "nv12"
}

// An empty upload format leaves the decode to the GPU
func planVideoEncode(caps *Capabilities, preset string, height, bitrate int, requestedHW bool, hdr hdrInfo, burn *burnIn, upload string) videoEncodePlan {
	hardware := requestedHW && caps != nil && caps.Selected != HWNone
	if burn != nil {
		hardware = hardware && caps.canBurnCUDA(hdr)
	}
	if !hardware {
		upload = ""
	}
	input, output := videoEncodeArgs(caps, preset, height, bitrate, hardware, hdr, burn, upload)
	return videoEncodePlan{input: input, output: output, hardware: hardware, burn: burn, upload: upload}
}

// Empty when the GPU can composite. Only the probe catches padded hardware buffer dimensions, so probe-off never qualifies
func (c *Capabilities) burnCUDABlocker(hdr hdrInfo) string {
	switch {
	case c == nil || c.Selected != HWNVENC:
		return ""
	case !c.hasFilter("scale_cuda") || !c.hasFilter("overlay_cuda"):
		return "the build has no CUDA overlay filters"
	case hdr.active() && !c.hasFilter("tonemap_cuda"):
		return "the build has no tonemap_cuda for an HDR source"
	case c.Probe == nil:
		return "the hardware probe is switched off, so CUDA composition was never qualified"
	case !c.Probe[HWNVENC].OK:
		return "the NVENC probe did not pass"
	case !c.Probe[HWNVENC].SubtitleOverlay:
		return "the CUDA subtitle composition probe did not pass"
	}
	return ""
}

func (c *Capabilities) canBurnCUDA(hdr hdrInfo) bool {
	return c != nil && c.Selected == HWNVENC && c.burnCUDABlocker(hdr) == ""
}

func (p videoEncodePlan) commandArgs(threads int) []string {
	args := ffmpegrun.QuietArgs("-filter_threads", strconv.Itoa(filterThreads(p.hardware, threads)), "-y")
	if p.burn != nil {
		args = append(args, "-filter_complex_threads", strconv.Itoa(filterThreads(p.hardware, threads)))
	}
	return args
}

// Burn-in replaces the plain video mapping, because the encode reads the graph output
func videoMapArgs(burn *burnIn) []string {
	if burn == nil {
		return []string{"-map", "0:v:0", "-an"}
	}
	return []string{"-map", "[vout]", "-an"}
}

// tonemap_cuda would otherwise read an untagged PQ source as a 10000 nit master and flatten the picture
const untaggedPQPeakNits = 1000

// 0 lets the filters read the peak from the frame. Only PQ needs it, since ffmpeg already assumes 1000 nits for HLG
func (h hdrInfo) overridePeakNits() float64 {
	if h.PeakNits > 0 || h.Transfer != "smpte2084" {
		return 0
	}
	return untaggedPQPeakNits
}

// tonemap takes multiples of the 100 nit reference white, tonemap_cuda multiples of 10 nits
const (
	tonemapPeakUnitNits     = 100
	cudaTonemapPeakUnitNits = 10
)

func peakOption(nits, unitNits float64) string {
	if nits <= 0 {
		return ""
	}
	return fmt.Sprintf(":peak=%g", nits/unitNits)
}

// Downscales first so the CPU tonemap runs at output resolution
func tonemapChain(height int, hdr hdrInfo) string {
	return fmt.Sprintf(
		"zscale=w=-2:h=%d:t=linear:npl=100,tonemap=tonemap=hable:desat=0%s,"+
			"zscale=t=bt709:m=bt709:p=bt709:r=tv,format=yuv420p",
		height, peakOption(hdr.overridePeakNits(), tonemapPeakUnitNits))
}

// Tonemaps entirely on the GPU via the tonemap_cuda filter from matinee-ffmpeg patch 0006
func cudaTonemapChain(height int, hdr hdrInfo) string {
	return fmt.Sprintf(
		"scale_cuda=-2:%d,tonemap_cuda=tonemap=hable:desat=0%s:format=nv12:p=bt709:t=bt709:m=bt709",
		height, peakOption(hdr.overridePeakNits(), cudaTonemapPeakUnitNits))
}

var cudaDecodeArgs = []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}

// Hardware subtitle composition is enabled only after the complete graph passed its probe
func videoEncodeArgs(caps *Capabilities, preset string, height, bitrateKbps int, useHW bool, hdr hdrInfo, burn *burnIn, upload string) (inputArgs []string, outputArgs []string) {
	if burn != nil && hdr.active() {
		adjusted := *burn
		adjusted.Matrix, adjusted.Range = "bt709", "tv"
		burn = &adjusted
	}
	bitrate := fmt.Sprintf("%dk", bitrateKbps)
	maxrate := fmt.Sprintf("%dk", bitrateKbps*3/2)
	bufsize := fmt.Sprintf("%dk", bitrateKbps*2)
	rate := []string{"-b:v", bitrate, "-maxrate", maxrate, "-bufsize", bufsize}
	if useHW && burn != nil && caps.canBurnCUDA(hdr) {
		inputArgs = append(inputArgs, caps.Probe[HWNVENC].InitArgs...)
		chain := fmt.Sprintf("scale_cuda=-2:%d:format=yuv420p", height)
		if hdr.active() {
			chain = strings.Replace(cudaTonemapChain(height, hdr), "format=nv12", "format=yuv420p", 1)
		}
		if upload == "" {
			inputArgs = append(inputArgs, cudaDecodeArgs...)
		} else {
			// Both overlay inputs have to live on the device the init arguments named
			chain = "format=" + upload + ",hwupload," + chain
		}
		outputArgs = []string{"-filter_complex", subtitleComposite(chain, *burn, true), "-c:v", h264Encoder(HWNVENC)}
		outputArgs = append(outputArgs, caps.Probe[HWNVENC].EncArgs...)
		outputArgs = append(outputArgs, hwGOPArgs(HWNVENC)...)
		return inputArgs, append(outputArgs, rate...)
	}

	if useHW && burn == nil {
		switch caps.Selected {
		case HWNVENC:
			toGPU, fromGPU := "", "hwdownload,format=p010le,"
			if upload == "" {
				inputArgs = cudaDecodeArgs
			} else {
				toGPU, fromGPU = "format="+upload+",hwupload_cuda,", ""
			}
			vf := toGPU + fmt.Sprintf("scale_cuda=-2:%d:format=yuv420p", height)
			if hdr.active() {
				if caps.hasFilter("tonemap_cuda") {
					vf = toGPU + cudaTonemapChain(height, hdr)
				} else {
					vf = fromGPU + tonemapChain(height, hdr)
				}
			}
			outputArgs = []string{
				"-vf", vf,
				"-c:v", h264Encoder(HWNVENC),
				"-preset", "p4",
				"-profile:v", "high",
			}
			outputArgs = append(outputArgs, hwGOPArgs(HWNVENC)...)
			return inputArgs, append(outputArgs, rate...)
		case HWQSV, HWVAAPI:
			return intelEncodeArgs(caps, caps.Selected, height, hdr, rate, upload)
		}
	}

	if hdr.active() {
		outputArgs = append(videoFilterArgs(tonemapChain(height, hdr), burn), x264Args(preset)...)
		return inputArgs, append(outputArgs, rate...)
	}

	outputArgs = append(videoFilterArgs(fmt.Sprintf("scale=-2:%d", height), burn), x264Args(preset)...)
	outputArgs = append(outputArgs, "-pix_fmt", "yuv420p")
	return inputArgs, append(outputArgs, rate...)
}

func videoFilterArgs(chain string, burn *burnIn) []string {
	if burn == nil {
		return []string{"-vf", chain}
	}
	return []string{"-filter_complex", burnFilterComplex(chain, *burn)}
}

// QSV and VAAPI share a shape and keep the flags the boot probe proved. HDR tonemaps on the CPU first, since neither has a hardware tonemap
func intelEncodeArgs(caps *Capabilities, hw HWAccel, height int, hdr hdrInfo, rate []string, upload string) (inputArgs, outputArgs []string) {
	probe := caps.Probe[hw]
	inputArgs = append(inputArgs, probe.InitArgs...)

	scale, toGPU := "scale_qsv", "hwupload=extra_hw_frames=16"
	if hw == HWVAAPI {
		scale, toGPU = "scale_vaapi", "hwupload"
	}

	var vf string
	switch {
	case hdr.active():
		vf = tonemapChain(height, hdr) + ",format=nv12," + toGPU
	case upload == "" && caps.hasFilter(scale):
		inputArgs = append(inputArgs,
			"-hwaccel", string(hw),
			"-hwaccel_output_format", string(hw),
		)
		vf = fmt.Sprintf("%s=-2:%d", scale, height)
		if hw == HWVAAPI {
			vf += ":format=nv12"
		}
	default:
		// Without the hardware scaler or decoder the frames are resized on the CPU and only the encode runs on the GPU
		vf = fmt.Sprintf("scale=-2:%d:flags=bicubic,format=nv12,%s", height, toGPU)
	}

	outputArgs = append([]string{"-vf", vf, "-c:v", h264Encoder(hw)}, probe.EncArgs...)
	outputArgs = append(outputArgs, hwGOPArgs(hw)...)
	return inputArgs, append(outputArgs, rate...)
}

// Forced keyframes become IDR frames, scene cuts are off and B-frames are never references
func hwGOPArgs(hw HWAccel) []string {
	switch hw {
	case HWNVENC:
		// NVENC has no closed-GOP flag, the IDR itself flushes the reference list
		return []string{"-forced-idr", "1", "-no-scenecut", "1", "-bf", "2", "-b_ref_mode", "0"}
	case HWQSV:
		return []string{"-forced_idr", "1", "-adaptive_i", "0", "-flags", "+cgop", "-bf", "2"}
	case HWVAAPI:
		// VAAPI already encodes every forced keyframe as an IDR
		return []string{"-flags", "+cgop", "-bf", "2"}
	}
	return nil
}

// Scene-cut detection is off because the GOP is pinned to the grid, and a closed GOP keeps segments independent
func x264Args(preset string) []string {
	return []string{
		"-c:v", h264Encoder(HWNone),
		"-preset", preset,
		"-profile:v", "high",
		"-sc_threshold", "0",
		"-flags", "+cgop",
		"-bf", "2",
	}
}

func isHDR(colorTransfer string) bool {
	switch colorTransfer {
	case "smpte2084", "arib-std-b67":
		return true
	default:
		return false
	}
}

func subtitleVTTArgs(videoPath string, sub SubtitleRendition, out string) []string {
	input := videoPath
	mapArg := fmt.Sprintf("0:%d", sub.StreamIndex)
	if sub.SourcePath != "" {
		input = sub.SourcePath
		mapArg = "0:0"
	}
	return ffmpegrun.BatchArgs("-filter_threads", "1", "-y",
		"-i", input,
		"-map", mapArg,
		"-c:s", "webvtt",
		"-f", "webvtt", out,
	)
}

// Zero for either value takes the stereo layout
func audioEncodeArgs(bitrateKbps, channels int) []string {
	stereo, stereoKbps := audioRenditionLayout(0)
	if bitrateKbps <= 0 {
		bitrateKbps = stereoKbps
	}
	if channels <= 0 {
		channels = stereo
	}
	return []string{
		"-c:a", "aac",
		"-ac", strconv.Itoa(channels),
		"-ar", "48000",
		"-b:a", fmt.Sprintf("%dk", bitrateKbps),
	}
}
