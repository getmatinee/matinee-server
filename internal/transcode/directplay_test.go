// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The direct-play decision, above all the cases where the client's own abilities decide the answer

package transcode

import "testing"

const mp4Format = "mov,mp4,m4a,3gp,3g2,mj2"
const mkvFormat = "matroska,webm"

func directPlayInfo(videoCodec, format string, audioCodecs ...string) *MediaInfo {
	video := Stream{Index: 0, CodecType: "video", CodecName: videoCodec, PixFmt: "yuv420p", Profile: "High"}
	switch videoCodec {
	case "hevc", "hvc1", "hev1":
		video.Profile = "Main"
	}
	streams := []Stream{video}
	for i, codec := range audioCodecs {
		streams = append(streams, Stream{Index: i + 1, CodecType: "audio", CodecName: codec, Channels: 2})
	}
	return &MediaInfo{FormatName: format, Streams: streams}
}

func withPrimaryVideo(info *MediaInfo, mutate func(*Stream)) *MediaInfo {
	mutate(&info.Streams[0])
	return info
}

func TestCanDirectPlay(t *testing.T) {
	cases := []struct {
		name string
		info *MediaInfo
		path string
		caps ClientCapabilities
		want bool
	}{
		{"h264 aac mp4 for a client that says nothing", directPlayInfo("h264", mp4Format, "aac"), "/m/a.mp4", ClientCapabilities{}, true},
		{"hevc without client support", directPlayInfo("hevc", mp4Format, "aac"), "/m/a.mp4", ClientCapabilities{}, false},
		{"hevc with client support", directPlayInfo("hevc", mp4Format, "aac"), "/m/a.mp4", NewClientCapabilities([]string{"h264", "hevc"}, nil, nil), true},
		{"hevc alias spellings from the client", directPlayInfo("hevc", mp4Format, "aac"), "/m/a.mp4", NewClientCapabilities([]string{"HVC1"}, nil, nil), true},

		{"ac3 for a client that decodes it", directPlayInfo("h264", mp4Format, "ac3"), "/m/a.mp4", NewClientCapabilities(nil, []string{"aac", "ac3"}, nil), true},
		{"ac3 for a client that does not", directPlayInfo("h264", mp4Format, "ac3"), "/m/a.mp4", ClientCapabilities{}, false},
		{"eac3 where the client spells it ec-3", directPlayInfo("h264", mp4Format, "eac3"), "/m/a.mp4", NewClientCapabilities(nil, []string{"aac", "ec-3"}, nil), true},
		{"aac and ac3 side by side, client decodes both", directPlayInfo("h264", mp4Format, "aac", "ac3"), "/m/a.mp4", NewClientCapabilities(nil, []string{"aac", "ac3"}, nil), true},
		{"aac and ac3 side by side, client decodes only aac", directPlayInfo("h264", mp4Format, "aac", "ac3"), "/m/a.mp4", ClientCapabilities{}, false},
		{"dts where the client spells it dca", directPlayInfo("h264", mp4Format, "dts"), "/m/a.mp4", NewClientCapabilities(nil, []string{"dca"}, nil), true},
		{"pcm flavours fold to one token", directPlayInfo("h264", mp4Format, "pcm_s24le"), "/m/a.mp4", NewClientCapabilities(nil, []string{"pcm"}, nil), true},

		{"mkv for a client that demuxes it", directPlayInfo("h264", mkvFormat, "aac"), "/m/a.mkv", NewClientCapabilities(nil, nil, []string{"mp4", "mkv"}), true},
		{"mkv for a client that does not", directPlayInfo("h264", mkvFormat, "aac"), "/m/a.mkv", ClientCapabilities{}, false},
		{"mkv support does not imply webm", directPlayInfo("h264", mkvFormat, "aac"), "/m/a.webm", NewClientCapabilities(nil, nil, []string{"mp4", "mkv"}), false},
		{"the everything client on an mkv with ac3", directPlayInfo("hevc", mkvFormat, "ac3"), "/m/a.mkv", NewClientCapabilities([]string{"h264", "hevc"}, []string{"aac", "ac3"}, []string{"mp4", "mkv"}), true},

		{"one undecodable track poisons the file", directPlayInfo("h264", mkvFormat, "aac", "truehd"), "/m/a.mkv", NewClientCapabilities(nil, []string{"aac", "ac3"}, []string{"mkv"}), false},
		{"unless the client decodes that one too", directPlayInfo("h264", mkvFormat, "aac", "truehd"), "/m/a.mkv", NewClientCapabilities(nil, []string{"aac", "truehd"}, []string{"mkv"}), true},

		// Audio ability never unlocks video, and an unknown token is ignored
		{"audio support does not rescue an unsupported codec", directPlayInfo("hevc", mp4Format, "ac3"), "/m/a.mp4", NewClientCapabilities([]string{"h264"}, []string{"ac3"}, nil), false},
		{"av1 without limits is never copied", directPlayInfo("av1", mp4Format, "aac"), "/m/a.mp4", NewClientCapabilities([]string{"h264", "av1"}, nil, nil), false},
		{"an unknown client token is harmless", directPlayInfo("h264", mp4Format, "aac"), "/m/a.mp4", NewClientCapabilities([]string{"h264", "xyz"}, []string{"aac"}, nil), true},

		{"no audio track at all", directPlayInfo("h264", mp4Format), "/m/a.mp4", ClientCapabilities{}, false},
		{"no video stream", &MediaInfo{FormatName: mp4Format}, "/m/a.mp4", ClientCapabilities{}, false},
		{"vp9 without limits is never copied", directPlayInfo("vp9", mp4Format, "aac"), "/m/a.mp4", NewClientCapabilities([]string{"h264", "hevc"}, nil, nil), false},
		{"10-bit h264 must transcode", withPrimaryVideo(directPlayInfo("h264", mp4Format, "aac"), func(v *Stream) {
			v.PixFmt = "yuv420p10le"
			v.Profile = "High 10"
		}), "/m/a.mp4", ClientCapabilities{}, false},
		{"h264 above level 5.1 must transcode", withPrimaryVideo(directPlayInfo("h264", mp4Format, "aac"), func(v *Stream) {
			v.Level = 52
		}), "/m/a.mp4", ClientCapabilities{}, false},
		{"hevc main10 direct-plays", withPrimaryVideo(directPlayInfo("hevc", mp4Format, "aac"), func(v *Stream) {
			v.PixFmt = "yuv420p10le"
			v.Profile = "Main 10"
		}), "/m/a.mp4", NewClientCapabilities([]string{"hevc"}, nil, nil), true},
	}
	for _, tc := range cases {
		if got := CanDirectPlay(tc.info, tc.path, tc.caps); got != tc.want {
			t.Errorf("%s: CanDirectPlay = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAV1AndVP9PlayOnlyWithinTheLimitsOfTheClient(t *testing.T) {
	video := func(codec string, width, height int, fps float64, pixFmt string) *Stream {
		return &Stream{CodecName: codec, Width: width, Height: height, FrameRate: fps, PixFmt: pixFmt}
	}
	stick := []string{"av1:1920x1080:60:10", "av1:3840x2160:30:8", "vp9:3840x2160:60:8"}
	for _, tc := range []struct {
		name   string
		limits []string
		video  *Stream
		want   bool
	}{
		{"full HD within the first entry", stick, video("av1", 1920, 1080, 60, "yuv420p10le"), true},
		{"4K at the lower frame rate", stick, video("av1", 3840, 2160, 29.97, "yuv420p"), true},
		{"4K above the frame rate of its entry", stick, video("av1", 3840, 2160, 60, "yuv420p"), false},
		{"4K above the color depth of its entry", stick, video("av1", 3840, 2160, 30, "yuv420p10le"), false},
		{"entries of another codec do not count", stick, video("vp9", 1920, 1080, 30, "yuv420p10le"), false},
		{"59.94 frames are the 60 of the entry", stick, video("vp9", 3840, 2160, 59.94, "yuv420p"), true},
		{"an upright picture does not fit a wide entry", stick[:1], video("av1", 1080, 1920, 60, "yuv420p"), false},
		{"an upright picture with its own entry", []string{"av1:1080x1920:60:8"}, video("av1", 1080, 1920, 60, "yuv420p"), true},
		{"a picture wider than the entry", stick[:1], video("av1", 2560, 1080, 30, "yuv420p"), false},
		{"the sample entry spelling of the client", []string{"AV01:1920x1080:30:8"}, video("av1", 1920, 1080, 24, "yuv420p"), true},
		{"an unknown frame rate", stick, video("av1", 1920, 1080, 0, "yuv420p"), false},
		{"an unknown size", stick, video("av1", 0, 0, 30, "yuv420p"), false},
		{"4:4:4 is in no entry", stick, video("vp9", 1920, 1080, 30, "yuv444p"), false},
		{"entries that do not parse", []string{"av1", "av1:big:60:10", "av1:1920x1080", ""}, video("av1", 1280, 720, 30, "yuv420p"), false},
		{"limits never widen h264", []string{"h264:3840x2160:60:10"}, video("h264", 1920, 1080, 30, "yuv420p10le"), false},
	} {
		if got := CanCopyVideo(tc.video, NewClientCapabilities([]string{"h264", "av1", "vp9"}, nil, nil).WithVideoLimits(tc.limits)); got != tc.want {
			t.Errorf("%s: CanCopyVideo = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHDRNeedsAScreenThatShowsIt(t *testing.T) {
	for _, tc := range []struct {
		name, limit, transfer string
		want                  bool
	}{
		{"HDR10 on an HDR screen", "hevc:3840x2160:60:10:hdr", "smpte2084", true},
		{"HLG on an HDR screen", "hevc:3840x2160:60:10:hdr", "arib-std-b67", true},
		{"HDR10 on any other screen", "hevc:3840x2160:60:10", "smpte2084", false},
		{"a plain film on an HDR screen", "hevc:3840x2160:60:10:hdr", "bt709", true},
		{"a film that does not name its colors", "hevc:3840x2160:60:10", "", true},
	} {
		video := &Stream{CodecName: "hevc", Width: 3840, Height: 2160, FrameRate: 23.976, PixFmt: "yuv420p10le", ColorTransfer: tc.transfer}
		if got := (ClientCapabilities{}).WithVideoLimits([]string{tc.limit}).PlaysWithinLimits(video); got != tc.want {
			t.Errorf("%s: PlaysWithinLimits = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAPortraitPictureFitsTheQualityOfItsWidth(t *testing.T) {
	short := &MediaInfo{Streams: []Stream{{CodecType: "video", Width: 1080, Height: 1920}}}
	for maxHeight, want := range map[int]bool{0: true, 1080: true, 720: false} {
		if got := SourceFitsHeight(short, maxHeight); got != want {
			t.Errorf("1080x1920 within %dp = %v, want %v", maxHeight, got, want)
		}
	}
}

func TestCanCopyAudioChannelCap(t *testing.T) {
	caps := NewClientCapabilities(nil, []string{"aac", "ac3"}, nil)
	surround := &Stream{CodecName: "ac3", Channels: 6}
	stereo := &Stream{CodecName: "ac3", Channels: 2}

	// Serving the original file imposes no layout limit
	if !CanCopyAudio(surround, caps, 0) {
		t.Error("an uncapped copy rejected a surround track")
	}
	if CanCopyAudio(surround, caps, 2) {
		t.Error("a stereo-capped copy accepted a surround track")
	}
	if !CanCopyAudio(stereo, caps, 2) {
		t.Error("a stereo-capped copy rejected a stereo track")
	}
	if CanCopyAudio(nil, caps, 0) {
		t.Error("a missing stream was reported copyable")
	}
}

func TestSourceFitsBitrate(t *testing.T) {
	cases := []struct {
		name    string
		info    *MediaInfo
		size    int64
		maxKbps int
		want    bool
	}{
		{"above the cap is refused", &MediaInfo{BitRate: 8_000_000}, 0, 6000, false},
		{"exactly at the cap is allowed", &MediaInfo{BitRate: 6_000_000}, 0, 6000, true},
		{"zero cap means unlimited", &MediaInfo{BitRate: 80_000_000}, 0, 0, true},
		{"unknown container rate falls back to size over duration", &MediaInfo{Duration: 100}, 100_000_000, 6000, false},
		{"size fallback under the cap", &MediaInfo{Duration: 100}, 50_000_000, 6000, true},
		{"container rate wins over the file size", &MediaInfo{BitRate: 4_000_000, Duration: 100}, 100_000_000, 6000, true},
		{"nothing to judge passes", &MediaInfo{}, 0, 6000, true},
		{"nil info passes", nil, 100_000_000, 6000, true},
	}
	for _, tc := range cases {
		if got := SourceFitsBitrate(tc.info, tc.size, tc.maxKbps); got != tc.want {
			t.Errorf("%s: SourceFitsBitrate = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func audioOnlyInfo(format string, codecs ...string) *MediaInfo {
	info := &MediaInfo{FormatName: format}
	for i, codec := range codecs {
		info.Streams = append(info.Streams, Stream{Index: i, CodecType: "audio", CodecName: codec, Channels: 2})
	}
	return info
}

func TestDirectPlayAudioObstacle(t *testing.T) {
	negotiating := func(audio []string, containers []string) ClientCapabilities {
		return NewClientCapabilities([]string{"h264"}, audio, containers)
	}
	cases := []struct {
		name string
		info *MediaInfo
		path string
		caps ClientCapabilities
		want bool
	}{
		{"legacy client gets flac", audioOnlyInfo("flac", "flac"), "/m/a.flac", ClientCapabilities{}, true},
		{"video-only negotiation still counts as legacy for audio", audioOnlyInfo("flac", "flac"), "/m/a.flac", NewClientCapabilities([]string{"h264", "hevc"}, nil, []string{"mp4", "mkv"}), true},
		{"flac refused when the client decodes only aac", audioOnlyInfo("flac", "flac"), "/m/a.flac", negotiating([]string{"aac"}, []string{"mp4"}), false},
		{"flac allowed when the client decodes it", audioOnlyInfo("flac", "flac"), "/m/a.flac", negotiating([]string{"aac", "flac"}, []string{"mp4"}), true},
		{"opus in ogg needs only the codec", audioOnlyInfo("ogg", "opus"), "/m/a.opus", negotiating([]string{"aac", "opus"}, []string{"mp4"}), true},
		{"vorbis refused without the codec", audioOnlyInfo("ogg", "vorbis"), "/m/a.ogg", negotiating([]string{"aac", "opus"}, []string{"mp4"}), false},
		{"mp3 needs only the codec", audioOnlyInfo("mp3", "mp3"), "/m/a.mp3", negotiating([]string{"aac", "mp3"}, []string{"mp4"}), true},
		{"m4b is aac in mp4", audioOnlyInfo(mp4Format, "aac"), "/m/a.m4b", negotiating([]string{"aac"}, []string{"mp4"}), true},
		{"alac in m4a refused without the codec", audioOnlyInfo(mp4Format, "alac"), "/m/a.m4a", negotiating([]string{"aac"}, []string{"mp4"}), false},
		{"audio in mkv needs the demuxer", audioOnlyInfo(mkvFormat, "aac"), "/m/a.mka", negotiating([]string{"aac"}, []string{"mp4"}), false},
		{"audio in mkv with the demuxer", audioOnlyInfo(mkvFormat, "aac"), "/m/a.mka", negotiating([]string{"aac"}, []string{"mp4", "mkv"}), true},
		{"no audio stream at all", audioOnlyInfo("flac"), "/m/a.flac", negotiating([]string{"flac"}, nil), false},
		{"nil info for a negotiating client", nil, "/m/a.flac", negotiating([]string{"flac"}, nil), false},
	}
	for _, tc := range cases {
		if obstacle, name := DirectPlayAudioObstacle(tc.info, tc.path, tc.caps); (obstacle == "") != tc.want {
			t.Errorf("%s: DirectPlayAudioObstacle = %q %q, want direct play %v", tc.name, obstacle, name, tc.want)
		}
	}
}

func TestDirectPlayObstacleNamesWhatTheDeviceCannotPlay(t *testing.T) {
	all := NewClientCapabilities([]string{"h264", "hevc"}, []string{"aac", "ac3"}, []string{"mp4", "mkv"})
	cases := []struct {
		name         string
		info         *MediaInfo
		path         string
		wantObstacle string
		wantName     string
	}{
		{"nothing in the way", directPlayInfo("hevc", mkvFormat, "ac3"), "/m/a.mkv", "", ""},
		{"a picture the device does not decode", directPlayInfo("av1", mp4Format, "opus"), "/m/a.mp4", ObstacleVideo, "av1"},
		{"a second track the device does not decode", directPlayInfo("h264", mkvFormat, "aac", "dts"), "/m/a.mkv", ObstacleAudio, "dts"},
		{"a container the device does not open", directPlayInfo("h264", "avi", "aac"), "/m/a.avi", ObstacleContainer, "avi"},
		{"a film without sound", directPlayInfo("h264", mp4Format), "/m/a.mp4", ObstacleSilent, ""},
	}
	for _, tc := range cases {
		if obstacle, name := DirectPlayObstacle(tc.info, tc.path, all); obstacle != tc.wantObstacle || name != tc.wantName {
			t.Errorf("%s: got %q %q, want %q %q", tc.name, obstacle, name, tc.wantObstacle, tc.wantName)
		}
	}
}
