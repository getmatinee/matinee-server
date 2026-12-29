// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Canonical audiobook series names, so folder, NFO and catalog spellings of one series land on a single shelf

package metadata

import (
	"database/sql"
	"strings"

	"github.com/google/uuid"
)

var seriesFoldReplacer = strings.NewReplacer(
	"-", " ", "_", " ",
	"ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss",
	"Ä", "ae", "Ö", "oe", "Ü", "ue",
)

var seriesLeadingArticles = map[string]bool{
	"der": true, "die": true, "das": true, "the": true,
	"ein": true, "eine": true, "a": true, "an": true,
	"le": true, "la": true, "les": true, "el": true, "los": true,
}

// Folds case, punctuation, hyphen and underscore spelling, umlauts and one leading article, with no stemming so different series never collapse
func BookSeriesKey(name string) string {
	key := normalizeTitle(seriesFoldReplacer.Replace(name))
	fields := strings.Fields(key)
	if len(fields) > 1 && seriesLeadingArticles[fields[0]] {
		fields = fields[1:]
	}
	return strings.Join(fields, " ")
}

// Every writer of book_series converges on the library's existing spelling, the most used one when there are several
func ResolveBookSeriesSpelling(db *sql.DB, libraryID uuid.UUID, name string) string {
	trimmed := strings.TrimSpace(name)
	if db == nil || libraryID == uuid.Nil || trimmed == "" {
		return trimmed
	}
	key := BookSeriesKey(trimmed)
	if key == "" {
		return trimmed
	}
	rows, err := db.Query(`
		SELECT book_series FROM media
		WHERE library_id = $1 AND media_type = 'audiobook'
		  AND book_series IS NOT NULL AND book_series != ''
		GROUP BY book_series
		ORDER BY COUNT(*) DESC, book_series
	`, libraryID)
	if err != nil {
		return trimmed
	}
	defer rows.Close()
	for rows.Next() {
		var existing string
		if rows.Scan(&existing) != nil {
			continue
		}
		if BookSeriesKey(existing) == key {
			return existing
		}
	}
	_ = rows.Err()
	return trimmed
}
