// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the HLS variant ladder and H.264 codec tag selection

package transcode

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func h264Stream(w, h, kbps int) *Stream {
	return &Stream{CodecName: "h264", Width: w, Height: h, Profile: "High", Level: 40, BitRate: kbps * 1000}
}

func heights(vs []Variant) []int {
	out := make([]int, len(vs))
	for i, v := range vs {
		out[i] = v.Height
	}
	return out
}

func TestBuildVariantsLadder(t *testing.T) {
	// Every rung at or below the 1080p source, high to low, and no passthrough variant
	got := buildVariants(h264Stream(1920, 1080, 8000), 8000*1000, 0, 0)
	if want := []int{1080, 720, 480, 360}; !intsEqual(heights(got), want) {
		t.Fatalf("1080p ladder heights = %v, want %v", heights(got), want)
	}
	if got[0].Width != 1920 {
		t.Fatalf("top rung should keep source width, got %d", got[0].Width)
	}
}

func TestBuildVariantsBitrateCap(t *testing.T) {
	got := buildVariants(h264Stream(1920, 1080, 3000), 3000*1000, 0, 0)
	for _, v := range got {
		if v.BitrateKbps > 3000 {
			t.Fatalf("rung %dp bitrate %dk exceeds source 3000k", v.Height, v.BitrateKbps)
		}
	}
}

func TestBuildVariantsHEVCNotBitrateCapped(t *testing.T) {
	src := &Stream{CodecName: "hevc", Width: 1920, Height: 1080, BitRate: 3000 * 1000}
	got := buildVariants(src, 3000*1000, 0, 0)
	if got[0].BitrateKbps != 6000 {
		t.Fatalf("hevc 1080p rung should keep full 6000k, got %dk", got[0].BitrateKbps)
	}
}

func TestBuildVariantsHeightCap(t *testing.T) {
	got := buildVariants(h264Stream(1920, 1080, 8000), 8000*1000, 720, 0)
	if want := []int{720, 480, 360}; !intsEqual(heights(got), want) {
		t.Fatalf("capped ladder heights = %v, want %v", heights(got), want)
	}
}

func TestBuildVariantsAdminBitrateCap(t *testing.T) {
	got := buildVariants(h264Stream(1920, 1080, 8000), 8000*1000, 0, 2000)
	for _, v := range got {
		if v.BitrateKbps > 2000 {
			t.Fatalf("rung %dp bitrate %dk exceeds admin cap 2000k", v.Height, v.BitrateKbps)
		}
	}
}

func TestBuildVariantsCodecLevels(t *testing.T) {
	src := &Stream{CodecName: "hevc", Width: 3840, Height: 2160, BitRate: 40000 * 1000, FrameRate: 24}
	got := buildVariants(src, 40000*1000, 0, 0)
	if got[0].Height != 2160 {
		t.Fatalf("top rung = %dp, want 2160p", got[0].Height)
	}
	if want := "avc1.640033"; got[0].Codecs != want {
		t.Fatalf("2160p codecs = %q, want %q", got[0].Codecs, want)
	}
	for _, v := range got {
		if v.Height == 1080 && v.Codecs != "avc1.640028" {
			t.Fatalf("1080p codecs = %q, want avc1.640028", v.Codecs)
		}
	}
}

func TestH264CodecTag(t *testing.T) {
	cases := []struct {
		w, h int
		fps  float64
		want string
	}{
		{1920, 1080, 30, "avc1.640028"},
		{1280, 720, 0, "avc1.640028"},
		{1920, 1080, 60, "avc1.64002a"},
		{3840, 2160, 30, "avc1.640033"},
		{3840, 2160, 60, "avc1.640034"},
	}
	for _, c := range cases {
		if got := h264CodecTag(c.w, c.h, c.fps); got != c.want {
			t.Fatalf("h264CodecTag(%d, %d, %v) = %q, want %q", c.w, c.h, c.fps, got, c.want)
		}
	}
}

func intsEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestBuildVariantsDeclareTheWidthTheScalerWrites(t *testing.T) {
	for _, tc := range []struct {
		name       string
		srcW, srcH int
		want       map[int]int
	}{
		{"16:9 at 720 rounds 853.3 up to 854", 1280, 720, map[int]int{720: 1280, 480: 854, 360: 640}},
		{"full HD keeps exact widths", 1920, 1080, map[int]int{1080: 1920, 720: 1280, 480: 854}},
		{"scope source at 812 rounds 851.2 to 852", 1920, 812, map[int]int{720: 1702, 480: 1134, 360: 852}},
		{"wide 4K source rounds to the nearest even width", 3840, 1744, map[int]int{1080: 2378, 720: 1586, 480: 1056, 360: 792}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &Stream{CodecName: "hevc", Width: tc.srcW, Height: tc.srcH, FrameRate: 24}
			for _, v := range buildVariants(src, 0, 0, 0) {
				if want, ok := tc.want[v.Height]; ok && v.Width != want {
					t.Errorf("%dp declares width %d, the encoder writes %d", v.Height, v.Width, want)
				}
			}
		})
	}
}

func TestBuildVariantsScopeSourcesKeepTheirOwnSize(t *testing.T) {
	hevc := func(w, h int) *Stream { return &Stream{CodecName: "hevc", Width: w, Height: h, FrameRate: 24} }
	for _, tc := range []struct {
		name               string
		src                *Stream
		srcBitrate, maxH   int
		wantHeights        []int
		wantTopW, wantKbps int
	}{
		{"full HD scope film plays at 1920 wide with the 1080p rate", hevc(1920, 800), 0, 0, []int{800, 720, 480, 360}, 1920, 6000},
		{"4K scope film plays at 3840 wide with the 2160p rate", hevc(3840, 1744), 0, 0, []int{1744, 1080, 720, 480, 360}, 3840, 18000},
		{"slightly cropped encode still counts as full width", hevc(1916, 796), 0, 0, []int{796, 720, 480, 360}, 1916, 6000},
		{"720p scope film plays at 1280 wide with the 720p rate", hevc(1280, 536), 0, 0, []int{536, 480, 360}, 1280, 3000},
		{"odd source height encodes at the even height below", hevc(1920, 803), 0, 0, []int{802, 720, 480, 360}, 1918, 6000},
		{"H.264 scope source stays under its own bitrate", h264Stream(1920, 800, 4000), 4000 * 1000, 0, []int{800, 720, 480, 360}, 1920, 4000},
		{"requested 720p cap removes the source-size rung", hevc(1920, 800), 0, 720, []int{720, 480, 360}, 1728, 3000},
		{"16:9 source keeps the plain ladder", hevc(1920, 1080), 0, 0, []int{1080, 720, 480, 360}, 1920, 6000},
		{"1440p is no scope film and still tops out at 1080p", hevc(2560, 1440), 0, 0, []int{1080, 720, 480, 360}, 1920, 6000},
		{"narrow source between rungs gains nothing", hevc(720, 405), 0, 0, []int{360}, 640, 800},
		{"source below the lowest rung keeps its single fallback rung", hevc(640, 272), 0, 0, []int{272}, 640, 2500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildVariants(tc.src, tc.srcBitrate, tc.maxH, 0)
			if !slices.Equal(heights(got), tc.wantHeights) {
				t.Fatalf("heights = %v, want %v", heights(got), tc.wantHeights)
			}
			if got[0].Width != tc.wantTopW || got[0].BitrateKbps != tc.wantKbps {
				t.Errorf("top rung = %d wide at %dk, want %d wide at %dk", got[0].Width, got[0].BitrateKbps, tc.wantTopW, tc.wantKbps)
			}
			for i, v := range got {
				if v.Name != fmt.Sprintf("v%d", i) {
					t.Errorf("rung %d is named %s", i, v.Name)
				}
			}
		})
	}
}

func TestBuildVariantsCountAPortraitPictureByItsWidth(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		maxHeight     int
		want          []string
	}{
		{"full HD Short", 1080, 1920, 0, []string{"1080x1920@6000", "720x1280@3000", "480x854@1500", "360x640@800"}},
		{"held to 720p", 1080, 1920, 720, []string{"720x1280@3000", "480x854@1500", "360x640@800"}},
		{"4K Short", 2160, 3840, 0, []string{"2160x3840@18000", "1080x1920@6000", "720x1280@3000", "480x854@1500", "360x640@800"}},
		{"1440 wide tops out at 1080p like a landscape one", 1440, 2560, 0, []string{"1080x1920@6000", "720x1280@3000", "480x854@1500", "360x640@800"}},
		{"between two rungs keeps its own size", 608, 1080, 0, []string{"608x1080@3000", "480x852@1500", "360x640@800"}},
		{"below the lowest rung", 270, 480, 0, []string{"270x480@2500"}},
	} {
		var got []string
		for _, v := range buildVariants(&Stream{CodecName: "vp9", Width: tc.width, Height: tc.height, FrameRate: 30}, 0, tc.maxHeight, 0) {
			got = append(got, fmt.Sprintf("%dx%d@%d", v.Width, v.Height, v.BitrateKbps))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Players add the audio they pick to what a variant declares, so the declaration has to hold the heaviest rendition
func TestAVariantDeclaresItsVideoRateAndTheHeaviestAudio(t *testing.T) {
	stereo := AudioRendition{Channels: 2, BitrateKbps: 160}
	surround := AudioRendition{Channels: 6, BitrateKbps: 384}
	cases := []struct {
		name   string
		audios []AudioRendition
		want   int
	}{
		{"stereo only", []AudioRendition{stereo}, 3160000},
		{"surround only", []AudioRendition{surround}, 3384000},
		{"a surround track beside a stereo one", []AudioRendition{stereo, surround}, 3384000},
		{"a source without audio still leaves room for stereo", nil, 3160000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			variants := []Variant{{Name: "v0", BitrateKbps: 3000, Codecs: "avc1.640028"}, {Name: "v1", BitrateKbps: 800, Codecs: "avc1.64001e"}}
			declareAudio(variants, c.audios)
			if variants[0].Codecs != "avc1.640028,mp4a.40.2" || variants[1].Codecs != "avc1.64001e,mp4a.40.2" {
				t.Errorf("encoded renditions are declared as %q and %q, want AAC beside each video tag", variants[0].Codecs, variants[1].Codecs)
			}
			if variants[0].Bandwidth != c.want {
				t.Errorf("declared %d, want %d", variants[0].Bandwidth, c.want)
			}
			if variants[1].Bandwidth != c.want-2200000 {
				t.Errorf("the lower rung declared %d, want %d", variants[1].Bandwidth, c.want-2200000)
			}
		})
	}
}

func TestASessionDeclaresTheSurroundAudioItCarries(t *testing.T) {
	bin := t.TempDir()
	m := NewManager(ManagerConfig{CacheDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "missing-ffmpeg"), FFprobePath: filepath.Join(bin, "missing-ffprobe")})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	sess, err := m.CreateSession(context.Background(), SessionOptions{
		FileID: "file", InputPath: filepath.Join(bin, "film.mkv"),
		Info: &MediaInfo{Duration: 82, Streams: []Stream{
			{Index: 0, CodecType: "video", CodecName: "hevc", Width: 1920, Height: 1080, FrameRate: 24},
			{Index: 1, CodecType: "audio", CodecName: "ac3", Channels: 6},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Variants) == 0 {
		t.Fatal("the session has no variants")
	}
	for _, v := range sess.Variants {
		if want := (v.BitrateKbps + 384) * 1000; v.Bandwidth != want {
			t.Errorf("%s declares %d, want its %d kbps of video plus the 384 kbps of the surround rendition", v.Name, v.Bandwidth, v.BitrateKbps)
		}
	}
}
