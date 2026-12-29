// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the escaping of directory LIKE patterns

package database

import "testing"

func TestPathPrefixPattern(t *testing.T) {
	cases := []struct {
		name   string
		dirRel string
		want   string
	}{
		{
			name:   "plain folder",
			dirRel: "docs/Deep Sea",
			want:   "docs/Deep Sea/%",
		},
		{
			name:   "trailing slash is not doubled",
			dirRel: "docs/Deep Sea/",
			want:   "docs/Deep Sea/%",
		},
		{
			name:   "an underscore is a literal, not a single-character wildcard",
			dirRel: "docs/Deep_Sea",
			want:   `docs/Deep\_Sea/%`,
		},
		{
			name:   "a percent sign is a literal too",
			dirRel: "movies/100% Wolf",
			want:   `movies/100\% Wolf/%`,
		},
		{
			name:   "a backslash escapes itself",
			dirRel: `movies/AC\DC Live`,
			want:   `movies/AC\\DC Live/%`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PathPrefixPattern(tc.dirRel); got != tc.want {
				t.Errorf("PathPrefixPattern(%q) = %q, want %q", tc.dirRel, got, tc.want)
			}
		})
	}
}
