// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Providers, plugins and NFO files share one date reader, so every spelling they send has to land on the same day

package metadata

import (
	"testing"
	"time"
)

func TestReleaseDatesReadEverySpellingTheSourcesSend(t *testing.T) {
	day := func(y int, m time.Month, d int) *time.Time {
		t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return &t
	}
	cases := []struct {
		name  string
		value string
		want  *time.Time
	}{
		{"a full date is read", "2019-07-04", day(2019, time.July, 4)},
		{"an NFO timestamp keeps its day", "2019-07-04 21:30:00", func() *time.Time { t := time.Date(2019, time.July, 4, 21, 30, 0, 0, time.UTC); return &t }()},
		{"a year and month start on the first", "2019-07", day(2019, time.July, 1)},
		{"a bare year starts on January first", "2019", day(2019, time.January, 1)},
		{"padding is ignored", " 2019-07-04\n", day(2019, time.July, 4)},
		{"year zero is no date", "0000", nil},
		{"an empty value is no date", "", nil},
		{"prose is no date", "July 2019", nil},
	}
	for _, tc := range cases {
		got := ParseReleaseDate(tc.value)
		if (got == nil) != (tc.want == nil) || got != nil && !got.Equal(*tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
