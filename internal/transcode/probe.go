// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// ffprobe wrapper that parses a media file's format and streams into MediaInfo

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/ffmpegrun"
)

// Bundled matinee-ffmpeg binaries, resolved via PATH and installed at /usr/local/bin in the runtime image
const (
	FFmpegBin  = "ffmpeg"
	FFprobeBin = "ffprobe"
)

// Empty path means the bundled binary, and every entry point that takes a path resolves it through these
func ffmpegBin(path string) string {
	if path == "" {
		return FFmpegBin
	}
	return path
}

func ffprobeBin(path string) string {
	if path == "" {
		return FFprobeBin
	}
	return path
}

type MediaInfo struct {
	Duration   float64
	BitRate    int
	FormatName string
	Tags       map[string]string
	Streams    []Stream
	Chapters   []Chapter
}

// Start and End are seconds on the file's own timeline, and Title is empty when the file names none
type Chapter struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Title string  `json:"title"`
}

// What ffprobe prints for one chapter under -show_chapters
type ProbeChapter struct {
	StartTime string            `json:"start_time"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

// Chapters that cannot be parsed or have no length are left out, in the order the file lists them
func ParseChapters(raw []ProbeChapter) []Chapter {
	chapters := make([]Chapter, 0, len(raw))
	for _, ch := range raw {
		start, err1 := strconv.ParseFloat(ch.StartTime, 64)
		end, err2 := strconv.ParseFloat(ch.EndTime, 64)
		if err1 != nil || err2 != nil || end <= start || start < 0 {
			continue
		}
		chapters = append(chapters, Chapter{Start: start, End: end, Title: strings.TrimSpace(firstTag(ch.Tags, "title", "TITLE"))})
	}
	return chapters
}

var numberedChapterTitle = regexp.MustCompile(`^(?:\p{L}+\.?\s*)?#?\d+$|^\d{1,2}(?::\d{2}){1,2}(?:[.,]\d+)?$`)

// Drops chapters that ripping tools write at a fixed interval. The starts may differ by one second
func ShownChapters(chapters []Chapter) []Chapter {
	if len(chapters) < 3 {
		return chapters
	}
	interval := chapters[1].Start - chapters[0].Start
	for i, ch := range chapters {
		if ch.Title != "" && !numberedChapterTitle.MatchString(ch.Title) {
			return chapters
		}
		if i > 0 && math.Abs(ch.Start-chapters[i-1].Start-interval) > 1 {
			return chapters
		}
	}
	return nil
}

type Stream struct {
	Index         int
	CodecType     string
	CodecName     string
	CodecTag      string
	Profile       string
	PixFmt        string
	ColorTransfer string
	ColorSpace    string
	ColorRange    string
	Level         int
	Width         int
	Height        int
	Channels      int
	ChannelLayout string
	Language      string
	Title         string
	Default       bool
	Forced        bool
	AttachedPic   bool
	FrameRate     float64
	BitRate       int
	HDRPeakNits   float64
}

// The number a quality such as 1080p stands for, which is the width of a portrait picture
func (v *Stream) QualityHeight() int {
	if v.Width > 0 && v.Width < v.Height {
		return v.Width
	}
	return v.Height
}

type rawProbe struct {
	Format struct {
		Duration   string            `json:"duration"`
		BitRate    string            `json:"bit_rate"`
		FormatName string            `json:"format_name"`
		Tags       map[string]string `json:"tags"`
	} `json:"format"`
	Streams  []rawStream    `json:"streams"`
	Chapters []ProbeChapter `json:"chapters"`
}

type rawStream struct {
	Index         int               `json:"index"`
	CodecType     string            `json:"codec_type"`
	CodecName     string            `json:"codec_name"`
	CodecTag      string            `json:"codec_tag_string"`
	Profile       string            `json:"profile"`
	PixFmt        string            `json:"pix_fmt"`
	ColorTransfer string            `json:"color_transfer"`
	ColorSpace    string            `json:"color_space"`
	ColorRange    string            `json:"color_range"`
	Level         int               `json:"level"`
	Width         int               `json:"width"`
	Height        int               `json:"height"`
	Channels      int               `json:"channels"`
	ChannelLayout string            `json:"channel_layout"`
	AvgFrameRate  string            `json:"avg_frame_rate"`
	RFrameRate    string            `json:"r_frame_rate"`
	BitRate       string            `json:"bit_rate"`
	Duration      string            `json:"duration"`
	Tags          map[string]string `json:"tags"`
	Disposition   map[string]int    `json:"disposition"`
	SideData      []rawSideData     `json:"side_data_list"`
}

// ffprobe writes max_content as a number and max_luminance as a "num/den" string
type rawSideData struct {
	Type         string `json:"side_data_type"`
	MaxContent   int    `json:"max_content"`
	MaxLuminance string `json:"max_luminance"`
}

func Probe(ctx context.Context, ffprobePath, filePath string) (*MediaInfo, error) {
	return probeAs(ctx, ffprobePath, filePath, ffmpegrun.Playback)
}

func probeAs(ctx context.Context, ffprobePath, filePath string, class ffmpegrun.WorkClass) (*MediaInfo, error) {
	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		filePath,
	}

	out, err := ffmpegrun.Output(ctx, ffprobeBin(ffprobePath), args, class)
	if err != nil {
		return nil, err
	}
	return parseProbeJSON(out)
}

func parseProbeJSON(out []byte) (*MediaInfo, error) {
	var raw rawProbe
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse ffprobe output: %w", err)
	}

	info := &MediaInfo{
		FormatName: raw.Format.FormatName,
		Tags:       raw.Format.Tags,
	}
	info.Duration = parseFloat(raw.Format.Duration)
	info.BitRate = parseInt(raw.Format.BitRate)
	info.Chapters = ParseChapters(raw.Chapters)

	for _, rs := range raw.Streams {
		stream := Stream{
			Index:         rs.Index,
			CodecType:     rs.CodecType,
			CodecName:     strings.ToLower(rs.CodecName),
			CodecTag:      strings.ToLower(rs.CodecTag),
			Profile:       rs.Profile,
			PixFmt:        strings.ToLower(rs.PixFmt),
			ColorTransfer: strings.ToLower(rs.ColorTransfer),
			ColorSpace:    strings.ToLower(rs.ColorSpace),
			ColorRange:    strings.ToLower(rs.ColorRange),
			Level:         rs.Level,
			Width:         rs.Width,
			Height:        rs.Height,
			Channels:      rs.Channels,
			ChannelLayout: rs.ChannelLayout,
			BitRate:       parseInt(rs.BitRate),
			FrameRate:     parseFrameRate(rs.AvgFrameRate, rs.RFrameRate),
			HDRPeakNits:   hdrPeakNits(rs.SideData),
		}
		if rs.Tags != nil {
			stream.Language = firstTag(rs.Tags, "language", "LANGUAGE")
			stream.Title = firstTag(rs.Tags, "title", "TITLE")
			if stream.Title == "" {
				stream.Title = trackTitleFromHandler(firstTag(rs.Tags, "handler_name"))
			}
		}
		if rs.Disposition != nil {
			stream.Default = rs.Disposition["default"] == 1
			stream.Forced = rs.Disposition["forced"] == 1
			stream.AttachedPic = rs.Disposition["attached_pic"] == 1
		}

		if info.Duration == 0 {
			info.Duration = parseFloat(rs.Duration)
		}
		info.Streams = append(info.Streams, stream)
	}

	// FLAC and Ogg put Vorbis comments on the audio stream rather than the format, and format tags win on collision
	for _, rs := range raw.Streams {
		if rs.CodecType != "audio" || rs.Tags == nil {
			continue
		}
		if info.Tags == nil {
			info.Tags = map[string]string{}
		}
		for k, v := range rs.Tags {
			if _, exists := info.Tags[k]; !exists {
				info.Tags[k] = v
			}
		}
	}

	return info, nil
}

func (m *MediaInfo) videoStreams() []Stream {
	var out []Stream
	for _, s := range m.Streams {
		if s.CodecType == "video" && s.CodecName != "mjpeg" && s.CodecName != "png" {
			out = append(out, s)
		}
	}
	return out
}

func (m *MediaInfo) AudioStreams() []Stream {
	var out []Stream
	for _, s := range m.Streams {
		if s.CodecType == "audio" {
			out = append(out, s)
		}
	}
	return out
}

func (m *MediaInfo) SubtitleStreams() []Stream {
	var out []Stream
	for _, s := range m.Streams {
		if s.CodecType == "subtitle" {
			out = append(out, s)
		}
	}
	return out
}

func (m *MediaInfo) PrimaryVideo() *Stream {
	streams := m.videoStreams()
	if len(streams) == 0 {
		return nil
	}
	return &streams[0]
}

// mp4 muxers put a generic name such as "SoundHandler" into handler_name, which would otherwise label the track
func trackTitleFromHandler(name string) string {
	if strings.Contains(strings.ToLower(name), "handler") {
		return ""
	}
	return name
}

func firstTag(tags map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := tags[k]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseFloat(v string) float64 {
	v = strings.TrimSpace(v)
	if v == "" || v == "N/A" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0
	}
	return f
}

func parseInt(v string) int {
	v = strings.TrimSpace(v)
	if v == "" || v == "N/A" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

func parseFrameRate(values ...string) float64 {
	for _, v := range values {
		if f := parseRational(v); f > 0 {
			return f
		}
	}
	return 0
}

func parseRational(v string) float64 {
	v = strings.TrimSpace(v)
	if v == "" || v == "0/0" {
		return 0
	}
	num, den, ok := strings.Cut(v, "/")
	if !ok {
		return parseFloat(v)
	}
	d := parseFloat(den)
	if d == 0 {
		return 0
	}
	return parseFloat(num) / d
}

// Follows ffmpeg's own precedence in ff_determine_signal_peak, MaxCLL first and mastering display luminance as fallback
func hdrPeakNits(sd []rawSideData) float64 {
	var mastering float64
	for _, d := range sd {
		switch d.Type {
		case "Content light level metadata":
			if d.MaxContent > 0 {
				return float64(d.MaxContent)
			}
		case "Mastering display metadata":
			mastering = parseRational(d.MaxLuminance)
		}
	}
	return mastering
}
