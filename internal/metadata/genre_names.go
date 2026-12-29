// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// One name per genre in the library language, since providers and other tools deliver one genre in several languages and spellings

package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/google/uuid"
)

// Names follow TMDB's genre lists, and seriesNames and bookNames override names that suit only films
type genreConcept struct {
	names       map[string]string
	seriesNames map[string]string
	aliases     []string
	bookNames   map[string]string
	bookAliases []string
}

var genreConcepts = map[string]genreConcept{
	"action":    {names: langs("Action", "Action", "Action", "Azione", "Acción")},
	"adventure": {names: langs("Adventure", "Abenteuer", "Aventure", "Avventura", "Aventura"), bookAliases: []string{"Action & Abenteuer", "Action & Adventure", "Abenteuerreisen"}},
	"animation": {names: langs("Animation", "Animation", "Animation", "Animazione", "Animación")},
	"biography": {names: langs("Biography", "Biografie", "Biographie", "Biografia", "Biografía"), bookAliases: []string{"Biografien & Erinnerungen", "Biografien", "Erinnerungen", "Memoiren", "Biographies & Memoirs"}},
	"classics":  {names: langs("Classics", "Klassiker", "Classiques", "Classici", "Clásicos")},
	"comedy": {names: langs("Comedy", "Komödie", "Comédie", "Commedia", "Comedia"), bookNames: langs("Humor", "Humor", "Humour", "Umorismo", "Humor"),
		bookAliases: []string{"Comedy & Humor", "Comedy & Humour", "Satire", "Kabarett"}},
	"crime": {names: langs("Crime", "Krimi", "Crime", "Crime", "Crimen"), bookAliases: []string{"Krimis", "Detektive & Spannung", "Privatdetektive",
		"Traditionelle Krimis", "Historische Krimis", "Noir", "Polizei", "Organisiertes Verbrechen", "Mystery", "Mystery & Detective"}},
	"documentary":     {names: langs("Documentary", "Dokumentarfilm", "Documentaire", "Documentario", "Documental"), aliases: []string{"Doku", "Dokumentation"}},
	"drama":           {names: langs("Drama", "Drama", "Drame", "Dramma", "Drama")},
	"fairy_tales":     {names: langs("Fairy Tales", "Märchen", "Contes", "Fiabe", "Cuentos"), bookAliases: []string{"Märchen & Mythen", "Maerchen", "Sagen", "Fairy Tales & Folklore"}},
	"family":          {names: langs("Family", "Familie", "Familial", "Famiglia", "Familia")},
	"fantasy":         {names: langs("Fantasy", "Fantasy", "Fantastique", "Fantasy", "Fantasía"), bookAliases: []string{"Epic Fantasy", "Fantasy & Magie", "Drachen & Fabelwesen", "Paranormal & Urban Fantasy", "Urban Fantasy"}},
	"history":         {names: langs("History", "Historie", "Histoire", "Storia", "Historia"), aliases: []string{"Historical", "Geschichte"}, bookNames: langs("History", "Geschichte", "Histoire", "Storia", "Historia"), bookAliases: []string{"Historische Romane", "Historisch", "Antike", "Historical Fiction"}},
	"horror":          {names: langs("Horror", "Horror", "Horreur", "Horror", "Terror"), bookAliases: []string{"Gruselgeschichten", "Grusel", "Übernatürliches", "Paranormal"}},
	"kids":            {names: langs("Kids", "Kids", "Kids", "Kids", "Kids"), aliases: []string{"Children", "Kinder"}, bookNames: langs("Kids", "Kinder", "Enfants", "Bambini", "Infantil"), bookAliases: []string{"Kinder-Hörbücher", "Children's Audiobooks", "Kinderbücher"}},
	"music":           {names: langs("Music", "Musik", "Musique", "Musica", "Música")},
	"musical":         {names: langs("Musical", "Musical", "Comédie musicale", "Musical", "Musical")},
	"mystery":         {names: langs("Mystery", "Mystery", "Mystère", "Mistero", "Misterio")},
	"news":            {names: langs("News", "News", "News", "News", "News")},
	"non_fiction":     {names: langs("Non-Fiction", "Sachbuch", "Documents", "Saggistica", "No ficción"), bookAliases: []string{"Sachbücher", "Politik & Sozialwissenschaften", "Politik & Regierungen", "Politik", "Naturwissenschaften", "Psychologie", "Religion", "Bildung & Lernen", "Sprachen lernen", "Ratgeber", "Politics & Social Sciences"}},
	"podcast":         {names: langs("Podcast", "Podcast", "Podcast", "Podcast", "Podcast"), bookAliases: []string{"Podcasts"}},
	"politics":        {names: langs("Politics", "Politik", "Politique", "Politica", "Política")},
	"radio_play":      {names: langs("Audio Drama", "Hörspiel", "Fiction audio", "Radiodramma", "Radioteatro"), bookAliases: []string{"Hoerspiel", "Hörspiele", "Hoerspiele", "Hörspiel *", "Radio Drama", "Radio Play"}},
	"reality":         {names: langs("Reality", "Reality", "Reality", "Reality", "Reality"), aliases: []string{"Reality-TV", "Reality TV"}},
	"romance":         {names: langs("Romance", "Liebesfilm", "Romance", "Romance", "Romance"), seriesNames: map[string]string{"de": "Romantik"}, bookNames: langs("Romance", "Liebesroman", "Romance", "Romanzo rosa", "Romántica"), bookAliases: []string{"Liebesromane", "Romanze", "Liebe"}},
	"science_fiction": {names: langs("Science Fiction", "Science Fiction", "Science-Fiction", "Fantascienza", "Ciencia ficción"), aliases: []string{"Sci-Fi", "SciFi"}, bookAliases: []string{"Cyberpunk"}},
	"soap":            {names: langs("Soap", "Soap", "Feuilleton", "Soap", "Soap"), aliases: []string{"Soap Opera"}},
	"sport":           {names: langs("Sport", "Sport", "Sport", "Sport", "Deporte"), aliases: []string{"Sports"}},
	"talk":            {names: langs("Talk", "Talk", "Talk", "Talk", "Talk"), aliases: []string{"Talk Show"}},
	"thriller":        {names: langs("Thriller", "Thriller", "Thriller", "Thriller", "Suspense"), bookAliases: []string{"Psychothriller", "Technothriller", "Spionage", "Politik & Spionage"}},
	"true_crime":      {names: langs("True Crime", "True Crime", "True Crime", "True Crime", "True Crime")},
	"tv_movie":        {names: langs("TV Movie", "TV-Film", "Téléfilm", "Film TV", "Película de TV")},
	"war":             {names: langs("War", "Kriegsfilm", "Guerre", "Guerra", "Bélica"), seriesNames: map[string]string{"de": "Krieg"}},
	"western":         {names: langs("Western", "Western", "Western", "Western", "Western")},
}

// Editor order, and every other name an audiobook arrives with is dropped
var audiobookGenreOrder = []string{
	"crime", "thriller", "true_crime", "fantasy", "science_fiction", "horror", "adventure", "comedy", "romance",
	"history", "biography", "non_fiction", "classics", "fairy_tales", "kids", "radio_play", "podcast",
}

// Categories that name two audiobook genres at once
var combinedBookGenres = map[string][]string{
	"Hörspiel Kinder":  {"kids", "radio_play"},
	"Hoerspiel Kinder": {"kids", "radio_play"},
	"Kinderhörspiel":   {"kids", "radio_play"},
}

// TMDB lists a few series genres as two genres in one name
var combinedGenres = map[string][]string{
	"Action & Adventure":            {"action", "adventure"},
	"Sci-Fi & Fantasy":              {"science_fiction", "fantasy"},
	"Science-Fiction & Fantastique": {"science_fiction", "fantasy"},
	"War & Politics":                {"war", "politics"},
	"Guerre & Politique":            {"war", "politics"},
}

var (
	genreSpellings     = buildGenreSpellings()
	bookGenreSpellings = buildBookGenreSpellings()
)

func langs(en, de, fr, it, es string) map[string]string {
	return map[string]string{"en": en, "de": de, "fr": fr, "it": it, "es": es}
}

func buildGenreSpellings() map[string][]string {
	spellings := map[string][]string{}
	for key, concept := range genreConcepts {
		for _, name := range concept.names {
			spellings[GenreFoldKey(name)] = []string{key}
		}
		for _, name := range concept.seriesNames {
			spellings[GenreFoldKey(name)] = []string{key}
		}
		for _, alias := range concept.aliases {
			spellings[GenreFoldKey(alias)] = []string{key}
		}
	}
	for name, keys := range combinedGenres {
		spellings[GenreFoldKey(name)] = keys
	}
	return spellings
}

func buildBookGenreSpellings() map[string][]string {
	spellings := map[string][]string{}
	for _, key := range audiobookGenreOrder {
		concept := genreConcepts[key]
		for _, group := range [][]string{mapValues(concept.names), mapValues(concept.bookNames), concept.aliases, concept.bookAliases} {
			for _, name := range group {
				spellings[GenreFoldKey(name)] = []string{key}
			}
		}
	}
	for name, keys := range combinedBookGenres {
		spellings[GenreFoldKey(name)] = keys
	}
	return spellings
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// Case, spaces, hyphens, dots, underscores, slashes and ampersands do not count, and genreFoldSQL computes the same key
func GenreFoldKey(name string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(genreFoldIgnored, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
}

const genreFoldIgnored = " -._/&"

func genreFoldSQL(column string) string {
	expr := column
	for _, r := range genreFoldIgnored {
		expr = "REPLACE(" + expr + ", '" + string(r) + "', '')"
	}
	return database.SQLDialect().Fold(expr)
}

// Which names a genre list takes. Movies and series keep an unknown name, an audiobook only takes its curated genres
type GenreKind int

const (
	MovieGenres GenreKind = iota
	SeriesGenres
	AudiobookGenres
)

func GenreKindFor(mediaType string) GenreKind {
	switch {
	case mediaType == "audiobook":
		return AudiobookGenres
	case mediatype.IsSeries(mediaType):
		return SeriesGenres
	}
	return MovieGenres
}

// Splits combined genres, drops duplicates, and falls back to English for a language without names
func LocalizeGenres(names []string, language string, kind GenreKind) []string {
	lang := genreLanguage(language)
	spellings := genreSpellings
	if kind == AudiobookGenres {
		spellings = bookGenreSpellings
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		key := GenreFoldKey(name)
		if _, ok := seen[key]; ok || key == "" {
			return
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	for _, name := range SplitVocabularyList(names) {
		keys, known := spellings[GenreFoldKey(name)]
		if !known {
			if kind != AudiobookGenres {
				add(name)
			}
			continue
		}
		for _, key := range keys {
			add(genreConcepts[key].localized(lang, kind))
		}
	}
	return out
}

func AudiobookGenreChoices(language string) []string {
	lang := genreLanguage(language)
	out := make([]string, 0, len(audiobookGenreOrder))
	for _, key := range audiobookGenreOrder {
		out = append(out, genreConcepts[key].localized(lang, AudiobookGenres))
	}
	return out
}

func genreLanguage(language string) string {
	lang := strings.ToLower(strings.SplitN(strings.TrimSpace(language), "-", 2)[0])
	if _, ok := genreConcepts["drama"].names[lang]; !ok {
		return "en"
	}
	return lang
}

func (c genreConcept) localized(lang string, kind GenreKind) string {
	if name, ok := c.seriesNames[lang]; ok && kind == SeriesGenres {
		return name
	}
	if name, ok := c.bookNames[lang]; ok && kind == AudiobookGenres {
		return name
	}
	return c.names[lang]
}

// The genre tags of all tracks of an album in track order, as they were read from the files
func AlbumTagGenres(ctx context.Context, db *sql.DB, mediaID uuid.UUID) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT genres FROM media_files
		WHERE media_id = $1 AND genres IS NOT NULL AND genres <> '[]'
		ORDER BY COALESCE(disc_number, 0), COALESCE(track_number, 0), file_path`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var names []string
		if json.Unmarshal([]byte(raw), &names) == nil {
			all = append(all, names...)
		}
	}
	return all, rows.Err()
}

func MediaGenreNames(ctx context.Context, db *sql.DB, mediaID uuid.UUID) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT g.name FROM media_genres mg JOIN genres g ON g.id = mg.genre_id
		WHERE mg.media_id = $1 ORDER BY g.name`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// Slashes split names too, values without a letter go, and spellings that fold to one key are kept once
func CleanMusicGenres(names []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, value := range names {
		for part := range strings.SplitSeq(value, "/") {
			for _, name := range SplitVocabularyNames(part) {
				if !strings.ContainsFunc(name, unicode.IsLetter) {
					continue
				}
				key := GenreFoldKey(name)
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, name)
			}
		}
	}
	return out
}
