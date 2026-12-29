// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the episode-title sanitizer

package metadata

import "testing"

func TestSanitizeEpisodeTitle(t *testing.T) {
	cases := []struct {
		series string
		raw    string
		want   string
	}{
		{"Daredevil: Born Again", "Daredevil - Born Again - S02E02 - Shoot the Moon", "Shoot the Moon"},
		{"Daredevil: Born Again", "Daredevil: Born Again - S02E02 - Shoot the Moon", "Shoot the Moon"},
		{"Breaking Bad", "Breaking.Bad.S01E03.And.the.Bags.in.the.River", "And the Bags in the River"},
		{"Breaking Bad", "breaking_bad_1x03_gray_matter", "gray matter"},
		{"The Office", "The Office - S05 E12 - The Duel", "The Duel"},
		{"Dark", "Dark - S01E01", ""},
		{"Dark", "S01E01", ""},
		{"Lost", "Shoot the Moon", "Shoot the Moon"},
		{"", "Series - S02E02 - Name", "Series - Name"},
		{"Lost", "", ""},
		{"Alias", "Alias Grace - S01E01 - Part 1", "Grace - Part 1"},
		{"L'attaque", "L'attaque - S01E01 - Debut", "Debut"},
		{"Star", "Stardust", "Stardust"},
		{"Dark", "Dark Waters", "Waters"},
		{"Xenius", "Xenius - S2014E180 - Die Entstehung des Universums", "Die Entstehung des Universums"},
		{"Doku", "Concert 1920x800", "Concert 1920x800"},
		{"Show", "Show.S01E05.1080p.WEB-DL.x264-GRP", ""},
		{"Show", "Show.S01E05.REPACK.1080p.WEB.h264-GRP", ""},
		{"Show", "Show.S01E05.1080p.WEB-DL.DDP5.1.H.264-GRP", ""},
		{"Show", "Show - S01E05 - 1080p.WEB-DL.x264", ""},
		{"Vorstadtweiber", "Vorstadtweiber.S01E05.GERMAN.720p.WEB.x264-GRP", ""},
		{"Chasing Life", "Chasing.Life.S01E05.German.DL.1080p.WebRip.x264-GRP", ""},
		{"Show", "Show - S01E01 - Pilot", "Pilot"},
		{"Show", "Show - S01E02 - Part 2", "Part 2"},
		{"Show", "Show - S01E03 - 1984", "1984"},
		{"Show", "Show - S01E04 - 720", "720"},
		{"Show", "Show - S01E05 - Complete", "Complete"},
		{"Show", "Show.S01E05.The.Title.1080p.WEB-DL.x264-GRP", "The Title"},
		{"Show", "Show.S01E05.The.Title.German.DL.1080p.BluRay.x264-GRP", "The Title"},
		{"Show", "Show - S01E05 - Part 1 - 1080p BluRay x264", "Part 1"},
		{"Show", "Show - S01E05 - Planet Earth in 4K", "Planet Earth in 4K"},
		{"Show", "Show - S01E05 - The HDR Revolution", "The HDR Revolution"},
		{"Show", "Show - S01E05 - Learning German", "Learning German"},
	}
	for _, tc := range cases {
		if got := SanitizeEpisodeTitle(tc.series, tc.raw); got != tc.want {
			t.Errorf("SanitizeEpisodeTitle(%q, %q) = %q, want %q", tc.series, tc.raw, got, tc.want)
		}
	}
}
