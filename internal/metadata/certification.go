// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Age certification label selection and label-to-minimum-age mapping

package metadata

import (
	"strconv"
	"strings"
)

var certificationCountryFallbacks = []string{"DE", "US", "GB"}

// Prefers the configured country, then DE, US, GB and any non-empty label, and false means no usable label
func PickCertification(certs map[string]string, country string) (string, bool) {
	country = strings.ToUpper(strings.TrimSpace(country))
	tried := map[string]bool{}
	order := make([]string, 0, 1+len(certificationCountryFallbacks))
	if country != "" {
		order = append(order, country)
	}
	order = append(order, certificationCountryFallbacks...)
	for _, c := range order {
		if tried[c] {
			continue
		}
		tried[c] = true
		if label := strings.TrimSpace(certs[c]); label != "" {
			return label, true
		}
	}
	for c, label := range certs {
		if tried[strings.ToUpper(strings.TrimSpace(c))] {
			continue
		}
		if label = strings.TrimSpace(label); label != "" {
			return label, true
		}
	}
	return "", false
}

// Non-numeric labels only, since numeric systems like FSK fall back to the leading integer
var certificationAges = map[string]int{
	"G": 0,
	// GB BBFC also uses PG at age 8. The US reading wins here
	"PG":    6,
	"PG-13": 13,
	"R":     17,
	"NC-17": 18,
	"TV-Y":  0,
	"TV-Y7": 7,
	"TV-G":  0,
	"TV-PG": 7,
	"TV-14": 14,
	"TV-MA": 17,
	// GB BBFC. U is shared with FR
	"U":   0,
	"12A": 12,
	"12":  12,
	"15":  15,
	"18":  18,
	"R18": 18,
	"TP":  0,
}

// Falls back to the leading integer so "FSK 16" maps to 16, and nil for empty or unrecognizable labels
func CertificationAge(label string) *int {
	l := strings.ToUpper(strings.TrimSpace(label))
	if l == "" {
		return nil
	}
	if age, ok := certificationAges[l]; ok {
		return &age
	}
	start := -1
	for i := 0; i < len(l); i++ {
		if l[i] >= '0' && l[i] <= '9' {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	end := start
	for end < len(l) && l[end] >= '0' && l[end] <= '9' {
		end++
	}
	age, err := strconv.Atoi(l[start:end])
	if err != nil {
		return nil
	}
	return &age
}
