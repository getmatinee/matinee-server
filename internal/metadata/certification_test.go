// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for certification label picking and label-to-age mapping

package metadata

import "testing"

func TestPickCertification(t *testing.T) {
	certs := map[string]string{
		"DE": "16",
		"US": "R",
		"GB": "15",
		"FR": "12",
	}

	if label, ok := PickCertification(certs, "FR"); !ok || label != "12" {
		t.Errorf("configured country: got %q/%v, want 12/true", label, ok)
	}
	if label, ok := PickCertification(certs, ""); !ok || label != "16" {
		t.Errorf("empty country should fall back to DE: got %q/%v", label, ok)
	}
	if label, ok := PickCertification(certs, "de"); !ok || label != "16" {
		t.Errorf("country should be case-insensitive: got %q/%v", label, ok)
	}

	usOnly := map[string]string{"US": "PG-13"}
	if label, ok := PickCertification(usOnly, "DE"); !ok || label != "PG-13" {
		t.Errorf("US fallback: got %q/%v", label, ok)
	}
	gbOnly := map[string]string{"GB": "12A", "DE": "   "}
	if label, ok := PickCertification(gbOnly, "CH"); !ok || label != "12A" {
		t.Errorf("GB fallback should skip blank DE: got %q/%v", label, ok)
	}

	other := map[string]string{"JP": "R15+"}
	if label, ok := PickCertification(other, "DE"); !ok || label != "R15+" {
		t.Errorf("any-country fallback: got %q/%v", label, ok)
	}

	if label, ok := PickCertification(map[string]string{}, "DE"); ok || label != "" {
		t.Errorf("empty map: got %q/%v, want \"\"/false", label, ok)
	}
	if _, ok := PickCertification(map[string]string{"DE": "  "}, "DE"); ok {
		t.Error("blank-only map should not pick a label")
	}
}

func TestCertificationAgeTables(t *testing.T) {
	cases := []struct {
		label string
		want  int
	}{
		{"G", 0},
		{"PG", 6},
		{"PG-13", 13},
		{"R", 17},
		{"NC-17", 18},
		{"TV-Y", 0},
		{"TV-Y7", 7},
		{"TV-G", 0},
		{"TV-PG", 7},
		{"TV-14", 14},
		{"TV-MA", 17},
		{"U", 0},
		{"12A", 12},
		{"12", 12},
		{"15", 15},
		{"18", 18},
		{"R18", 18},
		{"TP", 0},
		{"pg-13", 13},
		{"  tv-ma  ", 17},
		{" r ", 17},
	}
	for _, tc := range cases {
		got := CertificationAge(tc.label)
		if got == nil {
			t.Errorf("CertificationAge(%q) = nil, want %d", tc.label, tc.want)
			continue
		}
		if *got != tc.want {
			t.Errorf("CertificationAge(%q) = %d, want %d", tc.label, *got, tc.want)
		}
	}
}

func TestCertificationAgeGenericFallback(t *testing.T) {
	cases := []struct {
		label string
		want  int
	}{
		{"16", 16},
		{"FSK 16", 16},
		{"FSK16", 16},
		{"fsk 12", 12},
		{"6+", 6},
		{"14A", 14},
		{"Ab 16 Jahren", 16},
		{"0", 0},
	}
	for _, tc := range cases {
		got := CertificationAge(tc.label)
		if got == nil {
			t.Errorf("CertificationAge(%q) = nil, want %d", tc.label, tc.want)
			continue
		}
		if *got != tc.want {
			t.Errorf("CertificationAge(%q) = %d, want %d", tc.label, *got, tc.want)
		}
	}
}

func TestCertificationAgeUnknown(t *testing.T) {
	for _, label := range []string{"", "   ", "NR", "Not Rated", "Exempt", "TBD"} {
		if got := CertificationAge(label); got != nil {
			t.Errorf("CertificationAge(%q) = %d, want nil", label, *got)
		}
	}
}
