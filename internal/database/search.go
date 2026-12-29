// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Literal word searches and spelling ranks shared by catalog, car and track candidate queries

package database

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

func EscapeLike(value string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
}

func searchWords(term string) []string {
	var words []string
	for word := range strings.FieldsSeq(SearchKey(term)) {
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return words
}

func wordPredicate(columns []string, argPos int) string {
	parts := make([]string, 0, len(columns))
	for _, column := range columns {
		parts = append(parts, fmt.Sprintf("%s LIKE $%d ESCAPE '!'", searchKeySQL(column), argPos))
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func SearchPredicate(columns []string, argPos int, term string) (string, []any) {
	var parts []string
	var args []any
	for _, word := range searchWords(term) {
		parts = append(parts, wordPredicate(columns, argPos+len(args)))
		args = append(args, "%"+EscapeLike(word)+"%")
	}
	if len(parts) == 0 {
		return "FALSE", nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}

func TrackSearchPredicate(alias string, argPos int, term string, extraColumns ...string) (string, []any) {
	return indexedSearchPredicate("media_files_search", alias, []string{alias + ".title", alias + ".artist"}, argPos, term, extraColumns...)
}

func EpisodeSearchPredicate(alias string, argPos int, term string) (string, []any) {
	return indexedSearchPredicate("tv_episodes_search", alias, []string{alias + ".title"}, argPos, term)
}

// Trigrams need three characters, so shorter words read every row
func indexedSearchPredicate(index, alias string, columns []string, argPos int, term string, extraColumns ...string) (string, []any) {
	var parts []string
	var args []any
	for _, word := range searchWords(term) {
		pos := argPos + len(args)
		args = append(args, "%"+EscapeLike(word)+"%")
		part := wordPredicate(columns, pos)
		if SQLDialect().Name() == string(BackendSQLite) && utf8.RuneCountInString(word) >= 3 {
			part = fmt.Sprintf("(%[1]s.rowid IN (SELECT rowid FROM %[2]s WHERE %[2]s MATCH $%[3]d) AND %[4]s)", alias, index, argPos+len(args), part)
			args = append(args, `"`+strings.ReplaceAll(word, `"`, `""`)+`"`)
		}
		if len(extraColumns) > 0 {
			part = "(" + part + " OR " + wordPredicate(extraColumns, pos) + ")"
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "FALSE", nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}

func SearchRank(column string, argPos int, term string) (string, []any) {
	plain := strings.ToLower(strings.TrimSpace(term))
	key := SearchKey(term)
	fold := SQLDialect().Fold(column)
	rank := fmt.Sprintf("CASE WHEN %s = $%d THEN 0 WHEN %s LIKE $%d ESCAPE '!' THEN 1 WHEN %s LIKE $%d ESCAPE '!' THEN 2 WHEN %s LIKE $%d ESCAPE '!' THEN 3 WHEN %s LIKE $%d ESCAPE '!' THEN 4 ELSE 5 END",
		fold, argPos, fold, argPos+1, fold, argPos+2, searchKeySQL(column), argPos+3, searchKeySQL(column), argPos+4)
	return rank, []any{plain, EscapeLike(plain) + "%", "%" + EscapeLike(plain) + "%", EscapeLike(key) + "%", "%" + EscapeLike(key) + "%"}
}
