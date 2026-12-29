// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The one place that answers whether a stream reaches the client untouched, for live direct play and offline copies alike

package transcode

func CanCopyVideo(v *Stream, caps ClientCapabilities) bool {
	if v == nil {
		return false
	}
	switch CanonicalVideoCodec(v.CodecName) {
	case "av1", "vp9":
		return caps.PlaysWithinLimits(v)
	}
	return CopyableH264(v) || (caps.HEVC() && CopyableHEVC(v))
}

// maxChannels of 0 accepts any layout, while offline renders cap it so a phone never downmixes surround
func CanCopyAudio(a *Stream, caps ClientCapabilities, maxChannels int) bool {
	if a == nil || !caps.SupportsAudioCodec(a.CodecName) {
		return false
	}
	if maxChannels > 0 && (a.Channels < 1 || a.Channels > maxChannels) {
		return false
	}
	return true
}

// MPEG-TS segments carry these two untouched, under the codec tag HLS names them by
var hlsCopyAudioTags = map[string]string{
	"ac3":  "ac-3",
	"eac3": "ec-3",
}

// Empty unless every audio track has the same codec, since an audio group in HLS holds one format
func hlsUniformAudioCodec(info *MediaInfo) string {
	if info == nil {
		return ""
	}
	codec := ""
	for _, a := range info.AudioStreams() {
		name := CanonicalAudioCodec(a.CodecName)
		if hlsCopyAudioTags[name] == "" || a.Channels < 1 || (codec != "" && name != codec) {
			return ""
		}
		codec = name
	}
	return codec
}

// The codec an HLS session of this file hands to this client untouched, or empty for the AAC renditions
func HLSAudioCopyCodec(info *MediaInfo, caps ClientCapabilities) string {
	codec := hlsUniformAudioCodec(info)
	if codec == "" || !caps.SupportsHLSAudioCodec(codec) {
		return ""
	}
	return codec
}

// What keeps a file from a device, each beside the codec or container it concerns
const (
	ObstacleVideo     = "video_codec"
	ObstacleAudio     = "audio_codec"
	ObstacleContainer = "container"
	ObstacleSilent    = "no_audio"
)

// Empty for a file the client plays as it is. The player picks its own audio track, so every track must decode and the container must demux
func DirectPlayObstacle(info *MediaInfo, path string, caps ClientCapabilities) (obstacle, name string) {
	if info == nil {
		return ObstacleVideo, ""
	}
	video := info.PrimaryVideo()
	if video == nil {
		return ObstacleVideo, ""
	}
	if !CanCopyVideo(video, caps) {
		return ObstacleVideo, CanonicalVideoCodec(video.CodecName)
	}
	audios := info.AudioStreams()
	if len(audios) == 0 {
		return ObstacleSilent, ""
	}
	for i := range audios {
		if !CanCopyAudio(&audios[i], caps, 0) {
			return ObstacleAudio, CanonicalAudioCodec(audios[i].CodecName)
		}
	}
	if container := ContainerToken(info, path); !caps.SupportsContainer(container) {
		return ObstacleContainer, container
	}
	return "", ""
}

func CanDirectPlay(info *MediaInfo, path string, caps ClientCapabilities) bool {
	obstacle, _ := DirectPlayObstacle(info, path, caps)
	return obstacle == ""
}

func SourceFitsHeight(info *MediaInfo, maxHeight int) bool {
	if maxHeight <= 0 {
		return true
	}
	video := info.PrimaryVideo()
	return video != nil && video.Height > 0 && video.QualityHeight() <= maxHeight
}

// From the container, else from file size over duration. Zero means the rate cannot be told
func SourceBitrateKbps(info *MediaInfo, sizeBytes int64) int {
	if info == nil {
		return 0
	}
	if info.BitRate > 0 {
		return info.BitRate / 1000
	}
	if sizeBytes > 0 && info.Duration > 0 {
		return int(float64(sizeBytes) * 8 / info.Duration / 1000)
	}
	return 0
}

// Zero cap is unlimited, and a source whose rate cannot be told passes
func SourceFitsBitrate(info *MediaInfo, sizeBytes int64, maxKbps int) bool {
	if maxKbps <= 0 {
		return true
	}
	kbps := SourceBitrateKbps(info, sizeBytes)
	return kbps <= 0 || kbps <= maxKbps
}

// Only general purpose containers are gated, since a decoder for a raw stream demuxes itself
func DirectPlayAudioObstacle(info *MediaInfo, path string, caps ClientCapabilities) (obstacle, name string) {
	if !caps.NegotiatesAudio() {
		return "", ""
	}
	if info == nil {
		return ObstacleAudio, ""
	}
	audios := info.AudioStreams()
	if len(audios) == 0 {
		return ObstacleSilent, ""
	}
	for i := range audios {
		if !caps.SupportsAudioCodec(audios[i].CodecName) {
			return ObstacleAudio, CanonicalAudioCodec(audios[i].CodecName)
		}
	}
	container := ContainerToken(info, path)
	if container == "" || container == "ogg" || caps.SupportsContainer(container) {
		return "", ""
	}
	return ObstacleContainer, container
}
