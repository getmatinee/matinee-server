// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Typo and abbreviation tolerant word matching, scored in Go so both dialects rank alike

package database

import (
	"cmp"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const fuzzyMaxCost = 2

const searchWordMemoLimit = 400000

var searchWordClassMembers = [][]string{
	{"dr", "doctor", "doktor", "docteur"},
	{"mr", "mister"},
	{"st", "saint", "sankt"},
	{"ste", "sainte"},
	{"vs", "versus"},
	{"pt", "part"},
	{"vol", "volume"},
	{"jr", "junior"},
	{"ft", "feat", "featuring"},
	{"and", "und", "et", "&"},
}

var searchRomanNumerals = []string{"ii", "iii", "iv", "v", "vi", "vii", "viii", "ix", "x",
	"xi", "xii", "xiii", "xiv", "xv", "xvi", "xvii", "xviii", "xix", "xx"}

var searchWordClasses = buildSearchWordClasses()

// Numeral classes start above the word classes, and n and its roman form share class numeralClass+n
const numeralClass = 100

func buildSearchWordClasses() map[string]int {
	classes := map[string]int{}
	for i, members := range searchWordClassMembers {
		for _, member := range members {
			classes[member] = i + 1
		}
	}
	for i, roman := range searchRomanNumerals {
		classes[strconv.Itoa(i+2)] = numeralClass + i + 2
		classes[roman] = numeralClass + i + 2
	}
	return classes
}

// Leading single-letter numerals read as words, so "V for Vendetta" never means 5
func searchWordClass(word string, first bool) int {
	if first && (word == "i" || word == "v" || word == "x") {
		return 0
	}
	return searchWordClasses[word]
}

type splitWords struct {
	words []string
	pairs []string
}

var searchWordMemo = struct {
	sync.Mutex
	entries map[string]splitWords
}{entries: map[string]splitWords{}}

// Pairs holds each two adjacent words joined, so "spiderman" can meet "Spider-Man"
func memoSearchWords(value string) splitWords {
	searchWordMemo.Lock()
	cached, ok := searchWordMemo.entries[value]
	searchWordMemo.Unlock()
	if ok {
		return cached
	}
	words := strings.Fields(SearchKey(value))
	entry := splitWords{words: words}
	for i := 1; i < len(words); i++ {
		entry.pairs = append(entry.pairs, words[i-1]+words[i])
	}
	searchWordMemo.Lock()
	if len(searchWordMemo.entries) >= searchWordMemoLimit {
		searchWordMemo.entries = map[string]splitWords{}
	}
	searchWordMemo.entries[value] = entry
	searchWordMemo.Unlock()
	return entry
}

type fuzzyToken struct {
	text  string
	runes []rune
	class int
	allow int
}

type FuzzyQuery struct {
	tokens  []fuzzyToken
	longest []int
	letters int
}

// Lower is better, cost first and then the candidate words no query word took
type FuzzyScore struct {
	Cost      int
	Unmatched int
}

func (a FuzzyScore) Compare(b FuzzyScore) int {
	if c := cmp.Compare(a.Cost, b.Cost); c != 0 {
		return c
	}
	return cmp.Compare(a.Unmatched, b.Unmatched)
}

func NewFuzzyQuery(term string) *FuzzyQuery {
	q := &FuzzyQuery{}
	for i, word := range strings.Fields(SearchKey(term)) {
		token := fuzzyToken{text: word, runes: []rune(word), class: searchWordClass(word, i == 0)}
		token.allow = editAllowance(token.runes, token.class)
		q.tokens = append(q.tokens, token)
		q.longest = append(q.longest, i)
		q.letters += len(token.runes)
	}
	slices.SortStableFunc(q.longest, func(a, b int) int {
		return cmp.Compare(len(q.tokens[b].runes), len(q.tokens[a].runes))
	})
	return q
}

// Short words, numbers, abbreviations and non-Latin scripts must match as typed
func editAllowance(runes []rune, class int) int {
	if class != 0 || len(runes) <= 4 {
		return 0
	}
	for _, r := range runes {
		if unicode.IsDigit(r) || unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return 0
		}
	}
	if len(runes) >= 9 {
		return 2
	}
	return 1
}

// The stage is worth running only for a query of four letters or more that could match anything the literal search did not
func (q *FuzzyQuery) Runs() bool {
	if q.letters < 4 {
		return false
	}
	for _, token := range q.tokens {
		if token.allow > 0 || token.class != 0 {
			return true
		}
	}
	return false
}

func (q *FuzzyQuery) SingleWord() bool {
	return len(q.tokens) == 1
}

func (q *FuzzyQuery) HasWholeWord(value string) bool {
	if len(q.tokens) != 1 || value == "" {
		return false
	}
	return slices.Contains(memoSearchWords(value).words, q.tokens[0].text)
}

// Drops every edit allowance, for a word the library already spells exactly that way
func (q *FuzzyQuery) Exact() {
	for i := range q.tokens {
		q.tokens[i].allow = 0
	}
}

// Every query word takes its own candidate word, the longest query word picking first
func (q *FuzzyQuery) Match(value string) (FuzzyScore, bool) {
	entry := memoSearchWords(value)
	words := entry.words
	if len(q.tokens) == 0 || len(q.tokens) > len(words) {
		return FuzzyScore{}, false
	}
	usable := min(len(words), 64)
	var used uint64
	total := 0
	for _, index := range q.longest {
		token := q.tokens[index]
		last := index == len(q.tokens)-1
		best, bestStart, bestWidth := -1, 0, 0
		for start := 0; start < usable && best != 0; start++ {
			if used&(1<<start) != 0 {
				continue
			}
			if cost, ok := token.cost(words[start], start == 0, last); ok && (best < 0 || cost < best) {
				best, bestStart, bestWidth = cost, start, 1
			}
			if start+1 < usable && used&(1<<(start+1)) == 0 {
				if cost, ok := token.cost(entry.pairs[start], start == 0, last); ok && (best < 0 || cost < best) {
					best, bestStart, bestWidth = cost, start, 2
				}
			}
		}
		if best < 0 {
			return FuzzyScore{}, false
		}
		total += best
		if total > fuzzyMaxCost {
			return FuzzyScore{}, false
		}
		used |= 1 << bestStart
		if bestWidth == 2 {
			used |= 1 << (bestStart + 1)
		}
	}
	return FuzzyScore{Cost: total, Unmatched: len(words) - bits.OnesCount64(used)}, true
}

func (t fuzzyToken) cost(word string, first, last bool) (int, bool) {
	if word == t.text || t.class != 0 && t.class == searchWordClass(word, first) {
		return 0, true
	}
	if last && len(t.runes) >= 3 && strings.HasPrefix(word, t.text) {
		return 0, true
	}
	if t.allow == 0 {
		return 0, false
	}
	if lead, _ := utf8.DecodeRuneInString(word); lead != t.runes[0] {
		return 0, false
	}
	length := utf8.RuneCountInString(word)
	if length > len(t.runes)+t.allow || length < len(t.runes)-t.allow {
		return 0, false
	}
	distance := alignmentDistance(t.runes, []rune(word))
	return distance, distance <= t.allow
}

// Optimal string alignment, edits counted as Levenshtein plus the swap of two adjacent letters
func alignmentDistance(a, b []rune) int {
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	beforePrevious := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			substitution := 1
			if a[i-1] == b[j-1] {
				substitution = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+substitution)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				current[j] = min(current[j], beforePrevious[j-2]+1)
			}
		}
		beforePrevious, previous, current = previous, current, beforePrevious
	}
	return previous[len(b)]
}
