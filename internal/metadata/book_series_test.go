// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The series guard in the album matcher must fold a name exactly like the canonicalizer that writes media.book_series

package metadata

import "testing"

func TestSeriesAgree(t *testing.T) {
	agreeing := [][2]string{
		{"TKKG", "TKKG Retro-Archiv 1"},
		{"tkkg", "TKKG"},
		{"Die drei Fragezeichen", "Drei Fragezeichen"},
		{"Geister-Schocker", "Geister Schocker"},
		{"Kaenguru-Chroniken", "Känguru-Chroniken"},
		{"Der Herr der Ringe", "Herr der Ringe"},
	}
	for _, pair := range agreeing {
		if !seriesAgree(pair[0], pair[1]) {
			t.Errorf("%q and %q name the same series", pair[0], pair[1])
		}
		if !seriesAgree(pair[1], pair[0]) {
			t.Errorf("%q and %q must agree in both directions", pair[1], pair[0])
		}
	}

	differing := [][2]string{
		{"Globi", "Papa Moll"},
		{"TKKG", "Fünf Freunde"},
		{"Bibi Blocksberg", "Benjamin Bluemchen"},
		{"TKKG", ""},
	}
	for _, pair := range differing {
		if seriesAgree(pair[0], pair[1]) {
			t.Errorf("%q and %q are not the same series", pair[0], pair[1])
		}
	}

	// The guard must accept every spelling the writer keys equal, or a match is vetoed for a spelling the library merges
	for _, pair := range agreeing {
		if BookSeriesKey(pair[0]) == BookSeriesKey(pair[1]) && !seriesAgree(pair[0], pair[1]) {
			t.Errorf("%q and %q key equal but do not agree", pair[0], pair[1])
		}
	}
}
