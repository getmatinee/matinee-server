// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Proves burn-in against a hand-built VobSub pair, since ffmpeg has no encoder that turns text into a bitmap subtitle

package transcode

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func burnTestBackends(t *testing.T, ffmpeg string) []*Capabilities {
	t.Helper()
	backends := []*Capabilities{caps(HWNone)}
	if os.Getenv("MATINEE_TEST_GPU") != "" {
		gpu := detectCapabilities(context.Background(), hostDetection(), ffmpeg, false)
		result := probeNVENC(context.Background(), ffmpeg, gpu, runProbeEncode)
		if !result.OK || !result.SubtitleOverlay {
			t.Fatalf("CUDA subtitle probe failed: %+v", result)
		}
		gpu.Selected, gpu.Probe = HWNVENC, map[HWAccel]ProbeResult{HWNVENC: result}
		backends = append(backends, gpu)
	}
	return backends
}

func TestBurnInHDRPaletteAndGeometry(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG for the HDR subtitle fixture")
	}
	dir := t.TempDir()
	black := filepath.Join(dir, "pq.mkv")
	runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "color=black:s=640x360:r=25:d=4",
		"-vf", "format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
		"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "pools=1:frame-threads=1:log-level=error", black)
	backends := burnTestBackends(t, ffmpeg)
	for _, color := range []struct {
		hex string
		rgb [3]float64
	}{
		{"808080", [3]float64{128, 128, 128}}, {"ff0000", [3]float64{255, 0, 0}}, {"00ff00", [3]float64{0, 255, 0}},
	} {
		t.Run(color.hex, func(t *testing.T) {
			dir := t.TempDir()
			idx := writeVobSubCues(t, dir, 640, 480, color.hex, [][2]float64{{1, 3}})
			source := filepath.Join(dir, "source.mkv")
			runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-i", black, "-i", idx, "-map", "0:v", "-map", "1:s", "-c", "copy", source)
			for _, backend := range backends {
				t.Run(string(backend.Selected), func(t *testing.T) {
					plan := planVideoEncode(backend, "veryfast", 180, 1000, true, hdrInfo{Transfer: "smpte2084"}, &burnIn{StreamIndex: 1}, "")
					graph := plan.output[1]
					after := ""
					if plan.hardware {
						after = "hwdownload,format=yuv420p,"
					}
					for _, sample := range []struct {
						crop     string
						expected [3]float64
					}{
						{"16:8:150:140", color.rgb}, {"16:8:0:0", [3]float64{}},
					} {
						measure := strings.Replace(graph, "[vout]", "[painted]", 1) + ";[painted]" + after + "select=gte(t\\,2),crop=" + sample.crop + ",format=rgb24[vout]"
						args := append([]string{"-v", "error", "-filter_complex_threads", "2"}, plan.input...)
						args = append(args, "-i", source, "-filter_complex", measure, "-map", "[vout]", "-an", "-frames:v", "1", "-f", "rawvideo", "-")
						data, err := exec.Command(ffmpeg, args...).Output()
						if err != nil {
							t.Fatalf("palette render: %v", err)
						}
						if len(data) != 16*8*3 {
							t.Fatalf("unexpected crop size %d", len(data))
						}
						for channel, expected := range sample.expected {
							var sum float64
							for i := channel; i < len(data); i += 3 {
								sum += float64(data[i])
							}
							got := sum / float64(len(data)/3)
							if math.Abs(got-expected) > 3 {
								t.Errorf("crop %s channel %d: got %.2f, want %.2f", sample.crop, channel, got, expected)
							}
						}
					}
				})
			}
		})
	}
}

// Draws one filled rectangle in colour 1, the palette entry the .idx sets to the cue colour
func vobsubSPU(x1, y1, x2, y2, stopTicks int) []byte {
	height := y2 - y1 + 1
	// Sixteen zero bits plus the colour is the RLE code for the rest of the line
	line := []byte{0x00, 0x01}
	var rle []byte
	for i := 0; i < (height+1)/2; i++ {
		rle = append(rle, line...)
	}
	topLen := len(rle)
	for i := 0; i < height/2; i++ {
		rle = append(rle, line...)
	}

	const rleOff = 4
	be := binary.BigEndian.AppendUint16
	area := []byte{
		byte(x1 >> 4), byte((x1&0xF)<<4 | x2>>8), byte(x2 & 0xFF),
		byte(y1 >> 4), byte((y1&0xF)<<4 | y2>>8), byte(y2 & 0xFF),
	}
	var cmds []byte
	cmds = append(cmds, 0x03)
	cmds = be(cmds, 0x0010)
	cmds = append(cmds, 0x04)
	cmds = be(cmds, 0x00F0)
	cmds = append(cmds, 0x05)
	cmds = append(cmds, area...)
	cmds = append(cmds, 0x06)
	cmds = be(cmds, uint16(rleOff))
	cmds = be(cmds, uint16(rleOff+topLen))
	cmds = append(cmds, 0x01, 0xFF)

	dcsqtOff := rleOff + len(rle)
	stopOff := dcsqtOff + 4 + len(cmds)
	var show []byte
	show = be(show, 0)
	show = be(show, uint16(stopOff))
	show = append(show, cmds...)
	var hide []byte
	hide = be(hide, uint16(stopTicks))
	hide = be(hide, uint16(stopOff))
	hide = append(hide, 0x02, 0xFF)

	body := append(append(rle, show...), hide...)
	var out []byte
	out = be(out, uint16(rleOff+len(body)))
	out = be(out, uint16(dcsqtOff))
	return append(out, body...)
}

// Wraps one subpicture in the MPEG-PS private stream the vobsub demuxer reads
func vobsubPES(payload []byte, pts90k int) []byte {
	pts := []byte{
		byte(0x21 | (pts90k>>29)&0x0E),
		byte((pts90k >> 22) & 0xFF),
		byte(0x01 | (pts90k>>14)&0xFE),
		byte((pts90k >> 7) & 0xFF),
		byte(0x01 | (pts90k<<1)&0xFE),
	}
	inner := append([]byte{0x80, 0x80, 0x05}, pts...)
	inner = append(inner, 0x20)
	inner = append(inner, payload...)
	out := []byte{0x00, 0x00, 0x01, 0xBD, byte(len(inner) >> 8), byte(len(inner) & 0xFF)}
	return append(out, inner...)
}

func writeVobSub(t *testing.T, dir string, width, height int, startS, stopS float64) string {
	t.Helper()
	return writeVobSubCues(t, dir, width, height, "ffffff", [][2]float64{{startS, stopS}})
}

func writeVobSubCues(t *testing.T, dir string, width, height int, color string, cues [][2]float64) string {
	t.Helper()
	palette := "000000, " + color + strings.Repeat(", 000000", 14)
	idx := fmt.Sprintf("# VobSub index file, v7\nsize: %dx%d\npalette: %s\nid: en, index: 0\n", width, height, palette)
	var data []byte
	for _, cue := range cues {
		spu := vobsubSPU(80, height*7/10, width-80, height*9/10, int((cue[1]-cue[0])*90000/1024))
		ms := int(cue[0] * 1000)
		idx += fmt.Sprintf("timestamp: %02d:%02d:%02d:%03d, filepos: %09x\n", ms/3600000, ms/60000%60, ms/1000%60, ms%1000, len(data))
		data = append(data, vobsubPES(spu, int(cue[0]*90000))...)
	}
	sub := filepath.Join(dir, "fixture.sub")
	if err := os.WriteFile(sub, data, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixture.idx")
	if err := os.WriteFile(path, []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runBurnCommand(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// Fast seek may miss the current cue, but the next one must paint and clear on both launch paths
func TestBurnInFastSeekAndHardware(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG for real subtitle tests")
	}
	dir := t.TempDir()
	idx := writeVobSubCues(t, dir, 640, 360, "ffffff", [][2]float64{{1, 5}, {10, 13}})
	black, source := filepath.Join(dir, "black.mkv"), filepath.Join(dir, "source.mkv")
	runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-f", "lavfi", "-i", "color=black:s=640x360:r=25:d=16",
		"-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-g", "50", "-sc_threshold", "0", black)
	runBurnCommand(t, ffmpeg, "-v", "error", "-y", "-i", black, "-i", idx, "-map", "0:v", "-map", "1:s", "-c", "copy", source)
	for _, backend := range burnTestBackends(t, ffmpeg) {
		t.Run(string(backend.Selected), func(t *testing.T) {
			plan := planVideoEncode(backend, "veryfast", 180, 1000, true, hdrInfo{}, &burnIn{StreamIndex: 1}, "")
			if plan.hardware != (backend.Selected == HWNVENC) {
				t.Fatal("encoder accounting disagrees with the qualified backend")
			}
			measure := func(path string, offset float64, painted bool) {
				t.Helper()
				luma := meanLumaAt(t, ffmpeg, []string{"-v", "error", "-i", path, "-ss", ftoa(offset), "-frames:v", "1", "-an", "-pix_fmt", "gray", "-f", "rawvideo", "-"})
				if (luma > 5) != painted {
					t.Fatalf("%s at %.1fs: mean=%f, subtitle wanted=%v", path, offset, luma, painted)
				}
			}
			for _, start := range []float64{4, 8, 14, 0} {
				out := filepath.Join(t.TempDir(), "segment.ts")
				runBurnCommand(t, ffmpeg, plan.segmentArgs(source, out, start, min(start+4, 16), 4, 25, 2)...)
				switch start {
				case 8:
					measure(out, 2.5, true)
				case 0:
					measure(out, 2, true)
				default:
					measure(out, min(2, 15-start), false)
				}
			}
			out := t.TempDir()
			runBurnCommand(t, ffmpeg, plan.hlsArgs(source, out, 4, 25, 1, 2)...)
			measure(filepath.Join(out, "seg-1.ts"), 2, false)
			measure(filepath.Join(out, "seg-2.ts"), 2.5, true)
			measure(filepath.Join(out, "seg-3.ts"), 2, false)
		})
	}
}

func meanLumaAt(t *testing.T, ffmpeg string, args []string) float64 {
	t.Helper()
	out, err := exec.Command(ffmpeg, args...).Output()
	if err != nil {
		t.Fatalf("ffmpeg %s: %v", strings.Join(args, " "), err)
	}
	if len(out) == 0 {
		t.Fatalf("ffmpeg produced no frame for %s", strings.Join(args, " "))
	}
	var sum float64
	for _, b := range out {
		sum += float64(b)
	}
	return sum / float64(len(out))
}

// Text subtitles cannot stand in, because ffmpeg's sub2video ignores anything but a bitmap
func TestBurnInPaintsABitmapSubtitle(t *testing.T) {
	ffmpeg := os.Getenv("MATINEE_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("set MATINEE_TEST_FFMPEG to run the burn-in fixture")
	}
	dir := t.TempDir()
	idx := writeVobSub(t, dir, 640, 360, 1, 9)
	source := filepath.Join(dir, "source.mkv")
	black := filepath.Join(dir, "black.mkv")

	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("-v", "error", "-y", "-f", "lavfi", "-i", "color=c=black:s=640x360:r=25",
		"-t", "10", "-c:v", "libx264", "-preset", "ultrafast", black)
	run("-v", "error", "-y", "-i", black, "-i", idx, "-map", "0:v", "-map", "1:s",
		"-c:v", "copy", "-c:s", "copy", source)

	frame := func(chain []string) []string {
		args := []string{"-v", "error", "-nostdin", "-i", source}
		args = append(args, chain...)
		return append(args, "-an", "-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "-")
	}
	plain := meanLumaAt(t, ffmpeg, frame([]string{
		"-map", "0:v:0", "-vf", "scale=-2:180,format=yuv420p,select=gte(t\\,3)"}))

	burn := &burnIn{StreamIndex: 1}
	graph := burnFilterComplex("scale=-2:180,format=yuv420p,select=gte(t\\,3)", *burn)
	burned := meanLumaAt(t, ffmpeg, frame([]string{"-filter_complex", graph, "-map", "[vout]"}))

	if plain != 0 {
		t.Fatalf("the black reference frame is not black, mean %v", plain)
	}
	if burned <= plain {
		t.Fatalf("burn-in painted nothing, mean %v against a reference of %v", burned, plain)
	}

	// Outside the cue the frame has to be black again, or the graph is painting constantly
	after := meanLumaAt(t, ffmpeg, frame([]string{
		"-filter_complex", burnFilterComplex("scale=-2:180,format=yuv420p,select=gte(t\\,9.5)", *burn),
		"-map", "[vout]"}))
	if after != 0 {
		t.Errorf("the subtitle is still painted after its cue ended, mean %v", after)
	}
}
