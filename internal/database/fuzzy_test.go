// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the forgiving word match behind the second search stage

package database

import "testing"

func TestFuzzyMatchForgivesOnlyWhatTheRulesAllow(t *testing.T) {
	cases := []struct {
		name, query, stored string
		want                bool
	}{
		{"one missing letter in a five letter word", "johny english", "Johnny English", true},
		{"the last word may be the start of a longer one", "johny eng", "Johnny English Reborn", true},
		{"two short words both typed wrong", "massiv atack", "Massive Attack", true},
		{"nine letters allow two edits", "tchaikovsky", "Tschaikowsky", true},
		{"two edits in a five letter word are too many", "masiv attack", "Massive Attack", false},
		{"the whole query costs two edits at most", "johny englsh rebon", "Johnny English Reborn", false},
		{"a swap of two letters is one edit", "jonhny english", "Johnny English", true},
		{"the first letter must match", "kristina", "Christina", false},
		{"four letters must match as typed", "last", "Fast", false},
		{"four letters forgive no swap either", "fats", "Fast", false},
		{"eight letters allow one edit", "scarfaec", "Scarface", true},
		{"eight letters allow no second edit", "scarfeac", "Scarface", false},
		{"three letters never run the stage", "abd", "Abc", false},
		{"three letters of abbreviation never run the stage", "vol", "Kill Bill: Volume 1", false},
		{"three letters across two words never run the stage", "dr x", "Doctor X", false},
		{"short abbreviated names never run the stage", "mr x", "Mister X", false},
		{"four letters with an abbreviation run the stage", "dr no", "Doctor No", true},
		{"numbers must match as typed", "2013", "2012", false},
		{"non-Latin words must match as typed", "\u043c\u043e\u0441\u043a\u0432\u044b", "\u041c\u043e\u0441\u043a\u0432\u0430", false},
		{"the same edit in Latin letters is forgiven", "moskwy", "Moskwa", true},
		{"joined words meet a hyphenated title", "spiderman", "Spider-Man", true},
		{"every query word needs its own candidate word", "kramer kramer", "Kramer vs. Lee", false},
		{"word order does not matter", "kramer kramer versus", "Kramer vs. Kramer", true},
		{"doctor and dr", "dr. who", "Doctor Who", true},
		{"doktor and dr", "doktor strange", "Dr. Strange", true},
		{"docteur and dr", "docteur jekyll", "Dr. Jekyll", true},
		{"mister and mr", "mister bean", "Mr. Bean", true},
		{"sankt and st", "sankt pauli", "St. Pauli", true},
		{"saint and ste are different classes", "saint anne", "Ste. Anne", false},
		{"sainte and ste", "sainte anne", "Ste. Anne", true},
		{"versus and vs", "kramer versus kramer", "Kramer vs. Kramer", true},
		{"part and pt", "back to the future pt 2", "Back to the Future Part II", true},
		{"volume and vol", "kill bill volume 1", "Kill Bill: Vol. 1", true},
		{"junior and jr", "junior soprano", "Jr. Soprano", true},
		{"featuring and ft", "drake featuring rihanna", "Drake ft. Rihanna", true},
		{"und and the ampersand", "rock und roll circus", "Rock & Roll Circus", true},
		{"and and the ampersand", "rock and roll circus", "Rock & Roll Circus", true},
		{"a digit meets a roman numeral", "rocky 5", "Rocky V", true},
		{"twenty meets xx", "chapter 20", "Chapter XX", true},
		{"twenty-one has no numeral class", "chapter 21", "Chapter XXI", false},
		{"different numerals never match", "rocky 3", "Rocky II", false},
		{"a leading v is a word, not five", "5 for vendetta", "V for Vendetta", false},
		{"the misspelled Harry Potter stays out", "hary poter filosofer", "Harry Potter and the Philosopher's Stone", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query := NewFuzzyQuery(tc.query)
			_, matched := query.Match(tc.stored)
			if got := query.Runs() && matched; got != tc.want {
				t.Errorf("%q against %q: runs=%t matched=%t, want %t", tc.query, tc.stored, query.Runs(), matched, tc.want)
			}
		})
	}
}

func TestFuzzyScoreCountsEditsAndLeftoverWords(t *testing.T) {
	cases := []struct {
		query, stored string
		want          FuzzyScore
	}{
		{"johny english", "Johnny English", FuzzyScore{Cost: 1}},
		{"johny english", "Johnny English Reborn", FuzzyScore{Cost: 1, Unmatched: 1}},
		{"tchaikovsky", "Pyotr Tschaikowsky", FuzzyScore{Cost: 2, Unmatched: 1}},
		{"dr who", "Doctor Who", FuzzyScore{}},
	}
	for _, tc := range cases {
		got, ok := NewFuzzyQuery(tc.query).Match(tc.stored)
		if !ok || got != tc.want {
			t.Errorf("%q against %q scored %+v ok=%t, want %+v", tc.query, tc.stored, got, ok, tc.want)
		}
	}
}

func TestOneWordFoundWholeIsMatchedExactly(t *testing.T) {
	query := NewFuzzyQuery("alien")
	if !query.SingleWord() || !query.HasWholeWord("Alien") || query.HasWholeWord("Aliens") {
		t.Fatal("the whole-word check does not tell Alien from Aliens")
	}
	if _, ok := query.Match("Woody Allen"); !ok {
		t.Fatal("alien should reach Allen before the word is pinned")
	}
	query.Exact()
	if _, ok := query.Match("Woody Allen"); ok || query.Runs() {
		t.Errorf("a pinned word still matched Allen or still runs the stage")
	}
	if !NewFuzzyQuery("volume").Runs() {
		t.Error("an abbreviation class word stopped running the stage")
	}
}

func TestEveryClassMemberIsItsOwnSearchKey(t *testing.T) {
	for member := range searchWordClasses {
		if key := SearchKey(member); key != member {
			t.Errorf("class member %q has the search key %q and can never match", member, key)
		}
	}
}
