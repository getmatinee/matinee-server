// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// How a running stream reaches its device, for the now-playing rows of the admins

package api

import (
	"context"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/remotemedia"
	"github.com/getmatinee/matinee-server/internal/transcode"
)

const (
	streamOriginal  = "original"
	streamContainer = "container"
	streamAudio     = "audio"
	streamVideo     = "video"
)

// Obstacles of transcode.DirectPlayObstacle are reasons too, under the names they have there
const (
	reasonQuality     = "quality"
	reasonHeightLimit = "height_limit"
	reasonRateLimit   = "bitrate_limit"
	reasonAudioTrack  = "audio_track"
	reasonSubtitle    = "subtitle"
	reasonDevice      = "device_failed"
)

// Kind names the most the server changes. The picture fields hold what the device receives, and ReasonCodec what it cannot play
type streamMode struct {
	Kind        string `json:"kind"`
	Reason      string `json:"reason,omitempty"`
	ReasonCodec string `json:"reason_codec,omitempty"`
	VideoCodec  string `json:"video_codec,omitempty"`
	AudioCodec  string `json:"audio_codec,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	BitrateKbps int    `json:"bitrate_kbps,omitempty"`
}

type streamKey struct{ user, file, device string }

type notedStream struct {
	mode      streamMode
	sessionID string
	at        time.Time
}

// Lives in memory only, and a stream that outlives a restart is noted again by its next request
type streamModes struct {
	mu    sync.Mutex
	noted map[streamKey]notedStream
}

func (m *streamModes) note(key streamKey, stream notedStream) {
	stream.at = time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noted == nil {
		m.noted = map[streamKey]notedStream{}
	}
	for other, old := range m.noted {
		if time.Since(old.at) > streamTokenLifetime {
			delete(m.noted, other)
		}
	}
	m.noted[key] = stream
}

func (m *streamModes) get(key streamKey) (notedStream, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stream, ok := m.noted[key]
	return stream, ok
}

func (claims *streamTokenClaims) streamKey() streamKey {
	return streamKey{user: claims.UserID, file: claims.FileID, device: claims.DeviceID}
}

// sizeBytes only fills in for a container that names no bitrate
func originalStream(info *transcode.MediaInfo, sizeBytes int64) streamMode {
	mode := streamMode{Kind: streamOriginal, BitrateKbps: transcode.SourceBitrateKbps(info, sizeBytes)}
	if info == nil {
		return mode
	}
	if video := info.PrimaryVideo(); video != nil {
		mode.VideoCodec = transcode.CanonicalVideoCodec(video.CodecName)
		mode.Width, mode.Height = video.Width, video.Height
	} else if audios := info.AudioStreams(); len(audios) > 0 {
		mode.AudioCodec = transcode.CanonicalAudioCodec(audios[0].CodecName)
	}
	return mode
}

// The picture of a converted session is its tallest rendition until one was served
func sessionStream(sess *transcode.Session, sizeBytes int64) streamMode {
	if !sess.Remux {
		mode := streamMode{Kind: streamVideo, VideoCodec: "h264"}
		if len(sess.Variants) > 0 {
			mode.Width, mode.Height = sess.Variants[0].Width, sess.Variants[0].Height
		}
		return mode
	}
	mode := originalStream(sess.Info, sizeBytes)
	mode.Kind = streamContainer
	for _, audio := range sess.Audios {
		if audio.Codec == "" {
			mode.Kind = streamAudio
		}
	}
	return mode
}

func (s *Server) noteSessionStream(claims *streamTokenClaims, sess *transcode.Session) {
	size, _ := remotemedia.Size(sess.InputPath)
	mode := sessionStream(sess, size)
	mode.Reason, mode.ReasonCodec = claims.Reason, claims.ReasonCodec
	s.streamModes.note(claims.streamKey(), notedStream{mode: mode, sessionID: sess.ID})
}

// The token says nothing about the source, so the first request after a restart looks at the file again
func (s *Server) noteDirectStream(ctx context.Context, claims *streamTokenClaims, filePath string) {
	if _, known := s.streamModes.get(claims.streamKey()); known {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := transcode.ProbeCached(probeCtx, transcode.FFprobeBin, filePath)
	if err != nil {
		return
	}
	size, _ := remotemedia.Size(filePath)
	s.streamModes.note(claims.streamKey(), notedStream{mode: directStream(claims, info, size)})
}

func directStream(claims *streamTokenClaims, info *transcode.MediaInfo, sizeBytes int64) streamMode {
	if claims.AudioKbps > 0 {
		return streamMode{Kind: streamAudio, AudioCodec: "aac", BitrateKbps: claims.AudioKbps, Reason: claims.Reason, ReasonCodec: claims.ReasonCodec}
	}
	return originalStream(info, sizeBytes)
}

// Nil for a stream this server never started, such as a download played offline
func (s *Server) streamModeOf(userID, fileID, deviceID string) *streamMode {
	stream, ok := s.streamModes.get(streamKey{user: userID, file: fileID, device: deviceID})
	if !ok {
		return nil
	}
	mode := stream.mode
	if mode.Kind == streamVideo {
		if sess, live := s.transcoder.Get(stream.sessionID); live {
			if variant, served := sess.ServedVariant(); served {
				mode.Width, mode.Height = variant.Width, variant.Height
			}
		}
	}
	return &mode
}

// The first rule that keeps a file from its device, the viewer's own wish before a limit. The height limit spares a device that names the size in its limits
type directPlayRules struct {
	burnsSubtitle   bool
	deviceFailed    bool
	wantsAudioTrack bool
	askedHeight     int
	maxHeight       int
	maxKbps         int
}

func (r directPlayRules) obstacle(info *transcode.MediaInfo, path string, size int64, caps transcode.ClientCapabilities) (reason, codec string) {
	switch {
	case r.burnsSubtitle:
		return reasonSubtitle, ""
	case r.deviceFailed:
		return reasonDevice, ""
	case r.wantsAudioTrack:
		return reasonAudioTrack, ""
	case !transcode.SourceFitsHeight(info, r.askedHeight):
		return reasonQuality, ""
	case !transcode.SourceFitsHeight(info, r.maxHeight) && !caps.PlaysWithinLimits(info.PrimaryVideo()):
		return reasonHeightLimit, ""
	case !transcode.SourceFitsBitrate(info, size, r.maxKbps):
		return reasonRateLimit, ""
	}
	return transcode.DirectPlayObstacle(info, path, caps)
}
