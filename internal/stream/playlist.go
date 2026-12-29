// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package stream builds the HLS master and media playlists of a transcode session
package stream

import (
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/transcode"
)

func tokenQuery(token string) string {
	if token == "" {
		return ""
	}
	return "?token=" + url.QueryEscape(token)
}

// Travels from the master playlist down to every subtitle segment, so the segment handler knows how far to move the cues
func subtitleQuery(token string, offsetMs int) string {
	q := tokenQuery(token)
	if offsetMs == 0 {
		return q
	}
	sep := "?"
	if q != "" {
		sep = "&"
	}
	return q + sep + SubtitleOffsetParam + "=" + strconv.Itoa(offsetMs)
}

// The query parameter that carries a subtitle timing offset in milliseconds
const SubtitleOffsetParam = "subtitle_offset_ms"

func BuildMaster(sess *transcode.Session, token string, subtitleOffsetMs int) string {
	q := tokenQuery(token)
	sq := subtitleQuery(token, subtitleOffsetMs)
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:6\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	hasAudio := len(sess.Audios) > 0
	hasSubs := false
	for _, sub := range sess.Subtitles {
		if !sub.BurnIn {
			hasSubs = true
			break
		}
	}

	for i, a := range sess.Audios {
		def := "NO"
		if a.Default {
			def = "YES"
		}
		channels := a.Channels
		if channels <= 0 {
			channels = 2
		}
		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"%d\",URI=\"a%d/index.m3u8%s\"\n",
			a.Name, a.Language, def, channels, i, q,
		)
	}

	for i, s := range sess.Subtitles {
		if s.BurnIn {
			continue
		}
		def := "NO"
		if s.Default {
			def = "YES"
		}
		forced := "NO"
		if s.Forced {
			forced = "YES"
		}
		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,FORCED=%s,URI=\"s%d/index.m3u8%s\"\n",
			s.Name, s.Language, def, forced, i, sq,
		)
	}

	for i, v := range sess.Variants {
		var attrs []string
		attrs = append(attrs, fmt.Sprintf("BANDWIDTH=%d", v.Bandwidth))
		attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", v.Width, v.Height))
		attrs = append(attrs, fmt.Sprintf("CODECS=%q", v.Codecs))
		if hasAudio {
			attrs = append(attrs, "AUDIO=\"aud\"")
		}
		if hasSubs {
			attrs = append(attrs, "SUBTITLES=\"subs\"")
		}
		b.WriteString("#EXT-X-STREAM-INF:")
		b.WriteString(strings.Join(attrs, ","))
		b.WriteString("\n")
		fmt.Fprintf(&b, "v%d/index.m3u8%s\n", i, q)
	}

	return b.String()
}

// All three media playlists carry the same discontinuity marks, because players align renditions by discontinuity sequence
func BuildVideoMedia(sess *transcode.Session, token string) string {
	return buildSegmentPlaylist(sess.VideoSegmentDurations(), sess.SegmentDuration, "seg-%d.ts", tokenQuery(token), sess.EncoderSwitches())
}

func BuildAudioMedia(sess *transcode.Session, token string) string {
	return buildSegmentPlaylist(sess.AudioSegmentDurations(), sess.SegmentDuration, "seg-%d.ts", tokenQuery(token), sess.EncoderSwitches())
}

func BuildSubtitleMedia(sess *transcode.Session, token string, offsetMs int) string {
	return buildSegmentPlaylist(sess.SubtitleSegmentDurations(), sess.SegmentDuration, "seg-%d.vtt", subtitleQuery(token, offsetMs), sess.EncoderSwitches())
}

func buildSegmentPlaylist(durations []float64, segDur float64, pattern, q string, discontinuities []int) string {
	target := int(math.Ceil(segDur))
	for _, d := range durations {
		if int(math.Ceil(d)) > target {
			target = int(math.Ceil(d))
		}
	}
	if target < 1 {
		target = 1
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:6\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", target)
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	for i, d := range durations {
		if i > 0 && slices.Contains(discontinuities, i) {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", d)
		fmt.Fprintf(&b, pattern+"%s\n", i, q)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}
