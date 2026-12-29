// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Player decode and demux abilities, and the one table that folds client spellings like "ec-3" and ffprobe ones like "eac3" together

package transcode

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

// Assumed for a client that advertises nothing, so an app sending no capabilities keeps playing h264 and aac in mp4
const (
	baselineVideoCodec = "h264"
	baselineAudioCodec = "aac"
	baselineContainer  = "mp4"
)

// The zero value is a client that reported nothing. hlsAudio lists what its HLS player decodes beyond AAC
type ClientCapabilities struct {
	video      map[string]bool
	audio      map[string]bool
	containers map[string]bool
	hlsAudio   map[string]bool
	limits     []decoderLimit
}

// Sent as "av1:3840x2160:60:10" with frame rate and bits per color, and with ":hdr" behind it when the screen shows HDR. Upright video has its own entry
type decoderLimit struct {
	codec         string
	width, height int
	fps           int
	depth         int
	hdr           bool
}

func NewClientCapabilities(video, audio, containers []string) ClientCapabilities {
	return ClientCapabilities{
		video:      canonicalSet(video, CanonicalVideoCodec),
		audio:      canonicalSet(audio, CanonicalAudioCodec),
		containers: canonicalSet(containers, canonicalContainer),
	}
}

func ClientCapabilitiesFromParams(video, audio, containers, limits string) ClientCapabilities {
	return NewClientCapabilities(splitParam(video), splitParam(audio), splitParam(containers)).WithVideoLimits(splitParam(limits))
}

func (c ClientCapabilities) SupportsVideoCodec(name string) bool {
	return capabilitySetHas(c.video, CanonicalVideoCodec(name), baselineVideoCodec)
}

func (c ClientCapabilities) SupportsAudioCodec(name string) bool {
	return capabilitySetHas(c.audio, CanonicalAudioCodec(name), baselineAudioCodec)
}

func (c ClientCapabilities) SupportsContainer(token string) bool {
	return capabilitySetHas(c.containers, canonicalContainer(token), baselineContainer)
}

func (c ClientCapabilities) WithHLSAudio(codecs []string) ClientCapabilities {
	c.hlsAudio = canonicalSet(codecs, CanonicalAudioCodec)
	return c
}

// Only what the client listed counts, since an HLS session always has AAC to fall back on
func (c ClientCapabilities) SupportsHLSAudioCodec(name string) bool {
	return c.hlsAudio[CanonicalAudioCodec(name)]
}

// Entries that do not parse are left out, so a client that spells one differently only gets the conversion
func (c ClientCapabilities) WithVideoLimits(limits []string) ClientCapabilities {
	c.limits = nil
	for _, raw := range limits {
		codec, rest, _ := strings.Cut(strings.TrimSpace(raw), ":")
		limit := decoderLimit{codec: CanonicalVideoCodec(codec), hdr: strings.HasSuffix(rest, ":hdr")}
		if n, err := fmt.Sscanf(rest, "%dx%d:%d:%d", &limit.width, &limit.height, &limit.fps, &limit.depth); err != nil || n != 4 {
			continue
		}
		c.limits = append(c.limits, limit)
	}
	return c
}

var plainPixelDepth = map[string]int{"yuv420p": 8, "yuv420p10le": 10}

// Unknown sizes, rates and pixel formats never fit, since the decoder would then have to prove itself while it plays
func (c ClientCapabilities) PlaysWithinLimits(v *Stream) bool {
	if v == nil {
		return false
	}
	depth := plainPixelDepth[v.PixFmt]
	if depth == 0 || v.Width <= 0 || v.Height <= 0 || v.FrameRate <= 0 {
		return false
	}
	codec := CanonicalVideoCodec(v.CodecName)
	return slices.ContainsFunc(c.limits, func(l decoderLimit) bool {
		return l.codec == codec && v.Width <= l.width && v.Height <= l.height && math.Round(v.FrameRate) <= float64(l.fps) && depth <= l.depth && (l.hdr || !isHDR(v.ColorTransfer))
	})
}

// Separates a trusted audio list from a client that advertises nothing
func (c ClientCapabilities) NegotiatesAudio() bool {
	return len(c.audio) > 0
}

// AV1 and VP9 go by the limits of the client instead, since their decoders often run in software
func (c ClientCapabilities) HEVC() bool {
	return c.SupportsVideoCodec("hevc")
}

// Empty set counts only the baseline token, so a missing field never reads as supporting everything
func capabilitySetHas(set map[string]bool, token, baseline string) bool {
	if len(set) == 0 {
		return token == baseline
	}
	return set[token]
}

func canonicalSet(names []string, canonical func(string) string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		if token := canonical(name); token != "" {
			out[token] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func splitParam(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

var videoCodecAliases = map[string]string{
	"avc":   "h264",
	"avc1":  "h264",
	"h.264": "h264",
	"x264":  "h264",
	"h265":  "hevc",
	"h.265": "hevc",
	"hvc1":  "hevc",
	"hev1":  "hevc",
	"x265":  "hevc",
	"av01":  "av1",
	"vp09":  "vp9",
	"vp9.0": "vp9",
}

var audioCodecAliases = map[string]string{
	"mp4a":     "aac",
	"aac_latm": "aac",
	"ac-3":     "ac3",
	"a_ac3":    "ac3",
	"ec-3":     "eac3",
	"e-ac-3":   "eac3",
	"ec3":      "eac3",
	"eac3-joc": "eac3",
	"dca":      "dts",
	"dts-hd":   "dts",
	"dtsc":     "dts",
	"dtse":     "dts",
	"dtsh":     "dts",
	"dtsl":     "dts",
	"mlp":      "truehd",
	"a_truehd": "truehd",
	"mpga":     "mp3",
	"mp2a":     "mp2",
	"a_opus":   "opus",
	"a_flac":   "flac",
	"a_vorbis": "vorbis",
}

var containerAliases = map[string]string{
	"matroska":   "mkv",
	"x-matroska": "mkv",
	"m4v":        "mp4",
	"mov":        "mp4",
	"m4a":        "mp4",
	"m4b":        "mp4",
	"oga":        "ogg",
	"opus":       "ogg",
	"3gp":        "mp4",
	"3g2":        "mp4",
	"ts":         "mpegts",
	"m2ts":       "mpegts",
	"mts":        "mpegts",
	"m2t":        "mpegts",
	"ogv":        "ogg",
}

// Unknown names pass through, so a new codec works under its ffprobe name
func CanonicalVideoCodec(name string) string {
	name = normalizeToken(name)
	if alias, ok := videoCodecAliases[name]; ok {
		return alias
	}
	// An RFC 6381 tag such as hvc1.1.6.L93.B0 carries profile and level after the codec
	if base, _, ok := strings.Cut(name, "."); ok {
		if alias, ok := videoCodecAliases[base]; ok {
			return alias
		}
	}
	return name
}

func CanonicalAudioCodec(name string) string {
	name = normalizeToken(name)
	// Every flavor of raw PCM decodes the same way, and ffprobe spells a dozen of them
	if strings.HasPrefix(name, "pcm_") {
		return "pcm"
	}
	if alias, ok := audioCodecAliases[name]; ok {
		return alias
	}
	if base, _, ok := strings.Cut(name, "."); ok {
		if alias, ok := audioCodecAliases[base]; ok {
			return alias
		}
	}
	return name
}

func canonicalContainer(name string) string {
	name = normalizeToken(name)
	name = strings.TrimPrefix(name, ".")
	if alias, ok := containerAliases[name]; ok {
		return alias
	}
	return name
}

func normalizeToken(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// The extension decides, and format_name only answers when the name carries none
func ContainerToken(info *MediaInfo, path string) string {
	if ext := canonicalContainer(filepath.Ext(path)); ext != "" && knownContainers[ext] {
		return ext
	}
	if info == nil {
		return ""
	}
	format := strings.ToLower(info.FormatName)
	switch {
	case strings.Contains(format, "mp4"), strings.Contains(format, "mov"), strings.Contains(format, "m4a"):
		return "mp4"
	case strings.Contains(format, "matroska"):
		return "mkv"
	case strings.Contains(format, "webm"):
		return "webm"
	case strings.Contains(format, "mpegts"):
		return "mpegts"
	case strings.Contains(format, "avi"):
		return "avi"
	case strings.Contains(format, "flv"):
		return "flv"
	case strings.Contains(format, "ogg"):
		return "ogg"
	}
	return ""
}

// Anything else falls through to the probed format, so a mislabelled file is judged by what it really is
var knownContainers = map[string]bool{
	"mp4":    true,
	"mkv":    true,
	"webm":   true,
	"mpegts": true,
	"avi":    true,
	"flv":    true,
	"ogg":    true,
}
