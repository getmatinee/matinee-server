// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Search keys tolerate spelling and typography without changing stored names or identity comparisons

package database

import (
	"database/sql"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const searchApostrophes = "'`\u00b4\u02bc\u2018\u2019\u201b\uff07"
const searchSeparators = "-.,:;!?/\\\"()[]{}\u2010\u2011\u2012\u2013\u2014\u2015\u2212\ufe58\ufe63\uff0d\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"

var searchLetters = []string{"\u00df", "ss", "\u00e6", "ae", "\u0153", "oe", "\u00f8", "o", "\u0142", "l", "\u0111", "d", "\u00f0", "d", "\u00fe", "th", "\u0127", "h", "\u0131", "i"}
var searchLetterReplacer = strings.NewReplacer(searchLetters...)
var searchDigraphs = strings.NewReplacer("ae", "a", "oe", "o", "ue", "u")

func SearchKey(value string) string {
	value = strings.Map(func(r rune) rune {
		if strings.ContainsRune(searchApostrophes, r) {
			return -1
		}
		return r
	}, strings.ToLower(value))
	value = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		if strings.ContainsRune(searchSeparators, r) {
			return ' '
		}
		return r
	}, norm.NFKD.String(value))
	value = searchDigraphs.Replace(searchLetterReplacer.Replace(value))
	return strings.Join(strings.Fields(value), " ")
}

func searchKeySQL(column string) string {
	return "matinee_search_key(" + column + ")"
}

func sqlText(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func searchMarkPattern() string {
	var pattern strings.Builder
	pattern.WriteByte('[')
	appendRange := func(lo, hi, stride rune) {
		if stride == 1 && lo != hi {
			pattern.WriteRune(lo)
			pattern.WriteByte('-')
			pattern.WriteRune(hi)
			return
		}
		for r := lo; r <= hi; r += stride {
			pattern.WriteRune(r)
		}
	}
	for _, r := range unicode.Mn.R16 {
		appendRange(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	for _, r := range unicode.Mn.R32 {
		appendRange(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	pattern.WriteByte(']')
	return pattern.String()
}

func ensureSearchFunctions(db *sql.DB) error {
	if SQLDialect().Name() == string(BackendSQLite) {
		return nil
	}
	expr := "normalize(translate(lower(COALESCE(value, '')), " + sqlText(searchApostrophes) + ", ''), NFKD)"
	expr = "regexp_replace(" + expr + ", " + sqlText(searchMarkPattern()) + ", '', 'g')"
	for i := 0; i < len(searchLetters); i += 2 {
		expr = "replace(" + expr + ", " + sqlText(searchLetters[i]) + ", " + sqlText(searchLetters[i+1]) + ")"
	}
	for _, digraph := range []string{"ae", "oe", "ue"} {
		expr = "replace(" + expr + ", '" + digraph + "', '" + digraph[:1] + "')"
	}
	expr = "translate(" + expr + ", " + sqlText(searchSeparators) + ", " + sqlText(strings.Repeat(" ", len([]rune(searchSeparators)))) + ")"
	expr = "trim(regexp_replace(" + expr + ", '[[:space:]]+', ' ', 'g'))"
	_, err := db.Exec("CREATE OR REPLACE FUNCTION matinee_search_key(value TEXT) RETURNS TEXT LANGUAGE SQL IMMUTABLE PARALLEL SAFE AS " + sqlText("SELECT "+expr))
	return err
}
