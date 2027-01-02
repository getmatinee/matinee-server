// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Release-name parsing plus the fetcher that walks the provider priority for movies, series and episodes and downloads artwork

package metadata

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/models"
	"golang.org/x/text/unicode/norm"
)

var (
	dashSubtitleRe  = regexp.MustCompile(`\s+[-–—]\s+.+$`)
	bracketGroupRe  = regexp.MustCompile(`\[[^\[\]]*\]|\{[^{}]*\}`)
	parenGroupRe    = regexp.MustCompile(`\(([^()]*)\)`)
	yearTokenRe     = regexp.MustCompile(`^((19|20)\d{2})(?:-[A-Za-z0-9]+)?$`)
	seasonEpisodeRe = regexp.MustCompile(`(?i)^s\d{1,4}(e\d{1,4})?$`)
)

// The words that mark one file of a movie split across several files
const (
	titlePartWords  = `part|pt`
	discPartWords   = `cd|disc|disk|dvd`
	partSuffixWords = titlePartWords + `|` + discPartWords
)

// Part markers must be cut off by a dot, underscore or hyphen, and "part" and "pt" also joined to their number
var (
	partSuffixRe = regexp.MustCompile(
		`(?i)^(.*[^\s._-])\s*[._-]\s*(?:(?:` + titlePartWords + `)0*(\d{1,2})|(?:` + discPartWords + `)[\s._-]*0*(\d{1,2}))$`)
	bracketPartSuffixRe = regexp.MustCompile(
		`(?i)^(.*[^\s._-])[\s._-]*[(\[]\s*(?:` + partSuffixWords + `)[\s._-]*0*(\d{1,2})\s*[)\]]$`)
	partMarkerRe = regexp.MustCompile(
		`(?i)[\s._-]*[(\[]?\b(?:(?:` + titlePartWords + `)0*\d{1,2}|(?:` + discPartWords + `)[\s._-]*0*\d{1,2})\b[)\]]?`)
)

func SplitPartSuffix(stem string) (string, int, bool) {
	s := strings.TrimSpace(stem)
	for _, re := range []*regexp.Regexp{bracketPartSuffixRe, partSuffixRe} {
		groups := re.FindStringSubmatch(s)
		if groups == nil {
			continue
		}
		number := 0
		for _, digits := range groups[2:] {
			if digits != "" {
				number, _ = strconv.Atoi(digits)
			}
		}
		if groups[1] == "" || number < 1 {
			return "", 0, false
		}
		return groups[1], number, true
	}
	return "", 0, false
}

func StripPartMarkers(title string) string {
	return strings.Join(strings.Fields(partMarkerRe.ReplaceAllString(title, " ")), " ")
}

var strongReleaseTags = map[string]struct{}{
	"480p": {}, "576p": {}, "720p": {}, "1080p": {}, "1080i": {}, "1440p": {},
	"2160p": {}, "4320p": {}, "4k": {}, "uhd": {},
	"bluray": {}, "blu-ray": {}, "bdrip": {}, "brrip": {}, "webrip": {},
	"web-dl": {}, "webdl": {}, "hdtv": {}, "dvdrip": {}, "dvdscr": {},
	"hdrip": {}, "remux": {}, "hdr": {}, "hdr10": {}, "hdr10+": {},
	"x264": {}, "x265": {}, "h264": {}, "h265": {}, "h.264": {}, "h.265": {},
	"hevc": {}, "avc": {}, "av1": {}, "xvid": {}, "divx": {},
	"aac": {}, "ac3": {}, "eac3": {}, "e-ac3": {}, "dts": {}, "dts-hd": {},
	"dtshd": {}, "truehd": {}, "atmos": {}, "dd5": {}, "dd5.1": {},
	"ddp5": {}, "ddp5.1": {}, "5.1": {}, "7.1": {},
}

var weakReleaseTags = map[string]struct{}{
	"proper": {}, "repack": {}, "extended": {}, "unrated": {}, "remastered": {},
	"complete": {}, "internal": {}, "limited": {}, "multi": {}, "dual": {},
	"subbed": {}, "dubbed": {}, "german": {}, "english": {}, "french": {},
	"italian": {}, "spanish": {}, "dl": {},
}

func isStrongTagAt(tokens []string, i int) bool {
	tok := strings.ToLower(tokens[i])
	if _, ok := strongReleaseTags[tok]; ok {
		return true
	}
	if seasonEpisodeRe.MatchString(tok) {
		return true
	}
	if idx := strings.IndexByte(tok, '-'); idx > 0 {
		if _, ok := strongReleaseTags[tok[:idx]]; ok {
			return true
		}
	}
	switch tok {
	case "web", "dv", "dolby":
		if i+1 < len(tokens) {
			next := strings.ToLower(tokens[i+1])
			if next == "dl" || next == "vision" || next == "atmos" || next == "digital" {
				return true
			}
			if _, ok := strongReleaseTags[next]; ok {
				return true
			}
		}
	}
	return false
}

func isReleaseJunkToken(tokens []string, i int) bool {
	if isStrongTagAt(tokens, i) {
		return true
	}
	tok := strings.ToLower(tokens[i])
	if _, ok := weakReleaseTags[tok]; ok {
		return true
	}
	return yearTokenRe.MatchString(tok)
}

func isTagPhrase(phrase string) bool {
	tokens := tokenizeReleaseName(phrase)
	if len(tokens) == 0 {
		return false
	}
	for i := range tokens {
		if !isReleaseJunkToken(tokens, i) {
			return false
		}
	}
	return true
}

func isSingleAlnum(s string) bool {
	if len(s) != 1 {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func mergeAcronymRuns(parts []string) []string {
	var out []string
	for i := 0; i < len(parts); {
		if isSingleAlnum(parts[i]) {
			j := i
			for j < len(parts) && isSingleAlnum(parts[j]) {
				j++
			}
			if j-i >= 2 {
				out = append(out, strings.Join(parts[i:j], "."))
				i = j
				continue
			}
		}
		out = append(out, parts[i])
		i++
	}
	return out
}

// Dots and underscores only separate when the name looks delimited by them, so "Mr. Robot" stays whole
func tokenizeReleaseName(s string) []string {
	spaces := len(strings.Fields(s)) - 1
	seps := strings.Count(s, ".") + strings.Count(s, "_")
	if seps >= 2 && spaces <= 1 {
		parts := strings.FieldsFunc(s, func(r rune) bool {
			return r == '.' || r == '_' || r == ' '
		})
		return mergeAcronymRuns(parts)
	}
	return strings.Fields(strings.ReplaceAll(s, "_", " "))
}

// Only explicitly tagged identifiers count. Bare numbers are often years, episode or part numbers
var providerTag = regexp.MustCompile(`(?i)[\[{](tmdb|tvdb|imdb)(?:id)?[-= :]+(tt[0-9]{5,12}|[0-9]{1,10})[\]}]`)

func StripProviderTags(name string) string {
	return strings.TrimSpace(providerTag.ReplaceAllString(name, ""))
}

func SourceIDs(path string, series bool) ProviderIDs {
	name := filepath.Base(path)
	if !series {
		name = filepath.Base(filepath.Dir(path)) + "/" + name
	}
	var ids ProviderIDs
	for _, tag := range providerTag.FindAllStringSubmatch(strings.ToLower(name), -1) {
		if tag[1] == "imdb" {
			if isIMDbID(tag[2]) {
				ids.IMDB = tag[2]
			}
		} else if id, err := strconv.ParseInt(tag[2], 10, 32); err == nil && id > 0 {
			ids.attribute(tag[1], strconv.FormatInt(id, 10))
		}
	}
	return ids
}

func (ids ProviderIDs) ConflictsWith(other ProviderIDs) bool {
	return ids.TMDB != "" && other.TMDB != "" && ids.TMDB != other.TMDB ||
		ids.TVDB != "" && other.TVDB != "" && ids.TVDB != other.TVDB ||
		ids.IMDB != "" && other.IMDB != "" && ids.IMDB != other.IMDB
}

// Movie and TV years sometimes differ by one between festival and general release
func MatchConflict(name string, year *int, title string, date *time.Time, tagged, stored ProviderIDs) string {
	if tagged.ConflictsWith(stored) {
		return "id"
	}
	if year != nil && date != nil && (date.Year() < *year-1 || date.Year() > *year+1) {
		return "year"
	}
	a, b := normalizeTitle(name), normalizeTitle(title)
	if len(a) >= 3 && len(b) >= 3 && titleSimilarity(a, b) == 0 {
		return "title"
	}
	return ""
}

// Turns a scene/release-style file or folder name into a human search title plus an optional release year
func ParseReleaseName(raw string) (string, *int) {
	s := StripProviderTags(raw)
	if s == "" {
		return "", nil
	}
	if base, _, ok := SplitPartSuffix(s); ok {
		s = base
	}

	var year *int
	s = parenGroupRe.ReplaceAllStringFunc(s, func(group string) string {
		inner := strings.TrimSpace(group[1 : len(group)-1])
		if m := yearTokenRe.FindStringSubmatch(inner); m != nil {
			if y, err := strconv.Atoi(m[1]); err == nil {
				year = &y
			}
			return " "
		}
		if isTagPhrase(inner) {
			return " "
		}
		return group
	})
	s = bracketGroupRe.ReplaceAllString(s, " ")

	tokens := tokenizeReleaseName(s)
	if len(tokens) == 0 {
		return "", year
	}

	cut := len(tokens)
	for i := len(tokens) - 1; i > 0; i-- {
		m := yearTokenRe.FindStringSubmatch(tokens[i])
		if m == nil {
			continue
		}
		if i+1 < len(tokens) && !isReleaseJunkToken(tokens, i+1) {
			continue
		}
		if year == nil {
			if y, err := strconv.Atoi(m[1]); err == nil {
				year = &y
			}
		}
		cut = i
		break
	}

	title := tokens[:cut]
	for i := 1; i < len(title); i++ {
		if isStrongTagAt(title, i) {
			title = title[:i]
			break
		}
	}
	for len(title) > 1 {
		last := strings.ToLower(title[len(title)-1])
		if _, ok := weakReleaseTags[last]; !ok {
			break
		}
		title = title[:len(title)-1]
	}

	return strings.Join(strings.Fields(strings.Join(title, " ")), " "), year
}

func ExtractYearFromTitle(title string) *int {
	_, year := ParseReleaseName(title)
	return year
}

// Retry query after zero results, with everything after a colon or a spaced dash dropped
func simplifySearchTitle(title string) string {
	t := title
	if i := strings.Index(t, ":"); i > 0 {
		t = t[:i]
	}
	t = dashSubtitleRe.ReplaceAllString(t, "")
	return strings.TrimSpace(t)
}

func searchWithFallback(search func(string, *int) ([]SearchResult, error), title string, year *int) ([]SearchResult, error) {
	results, err := search(title, year)
	if err != nil || len(results) > 0 {
		return results, err
	}
	simplified := simplifySearchTitle(title)
	if simplified == "" || (simplified == title && year == nil) {
		return results, nil
	}
	return search(simplified, nil)
}

func normalizeTitle(s string) string {
	var b strings.Builder
	// File names from a Mac split an accented letter in two, which the filter below would drop the accent of
	for _, r := range strings.ToLower(norm.NFC.String(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else if unicode.IsSpace(r) {
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func pickBest(results []SearchResult, title string, year *int, strictness string) (SearchResult, bool) {
	want := normalizeTitle(title)
	if want == "" || len(results) == 0 {
		return SearchResult{}, false
	}
	if strictness != "lenient" && year != nil {
		// Filter before ranking so an exact-name remake cannot hide a valid candidate
		candidates := make([]SearchResult, 0, len(results))
		for _, r := range results {
			if r.ReleaseDate == nil || (r.ReleaseDate.Year() >= *year-1 && r.ReleaseDate.Year() <= *year+1) {
				candidates = append(candidates, r)
			}
		}
		if len(candidates) == 0 {
			return SearchResult{}, false
		}
		results = candidates
	}
	return pickBestScored(results, func(r SearchResult) float64 {
		return titleSimilarity(normalizeTitle(r.Title), want)
	}, year, strictness, true)
}

func titleSimilarity(got, want string) float64 {
	switch {
	case got == "" || want == "":
		return 0
	case got == want:
		return 4
	case strings.HasPrefix(got, want) || strings.HasPrefix(want, got):
		return 2
	case strings.Contains(got, want) || strings.Contains(want, got):
		return 1
	}
	return 0
}

// Titles that end the other score like a prefix, as "Die drei ??? und der Super-Papagei" carries "Der Super-Papagei"
func albumTitleSimilarity(got, want string) float64 {
	// Catalogs and rips join words differently, "Makler-Mafia" and "Makler Mafia", so the joined forms count too
	return max(albumTitleScore(got, want), albumTitleScore(strings.ReplaceAll(got, " ", ""), strings.ReplaceAll(want, " ", "")))
}

func albumTitleScore(got, want string) float64 {
	if s := titleSimilarity(got, want); s != 1 {
		return s
	}
	if strings.HasSuffix(got, want) || strings.HasSuffix(want, got) {
		return 2
	}
	return 1
}

// Albums can be reissued years later. Film and TV candidates have already passed the year filter
func pickBestScored(results []SearchResult, titleScoreOf func(SearchResult) float64, year *int, strictness string, rejectTies bool) (SearchResult, bool) {
	best := results[0]
	tied := false
	bestScore := -1.0
	bestTitleScore := 0.0
	bestYearContradicts := false
	for _, r := range results {
		titleScore := titleScoreOf(r)
		score := titleScore
		yearContradicts := false
		if year != nil && r.ReleaseDate != nil {
			switch diff := r.ReleaseDate.Year() - *year; diff {
			case 0:
				score += 2
			case 1, -1:
				score += 0.5
			default:
				yearContradicts = true
			}
		}
		if score == bestScore && r.ID != best.ID {
			tied = true
		}
		if score > bestScore {
			tied = false
			bestScore = score
			best = r
			bestTitleScore = titleScore
			bestYearContradicts = yearContradicts
		}
	}
	if rejectTies && tied && strictness == "strict" {
		return best, false
	}
	switch strictness {
	case "lenient":
		if bestTitleScore == 0 {
			return best, false
		}
	case "strict":
		if bestTitleScore <= 1 || (bestTitleScore == 2 && bestYearContradicts) {
			return best, false
		}
	default:
		if bestTitleScore == 0 || (bestTitleScore <= 2 && bestYearContradicts) {
			return best, false
		}
	}
	return best, true
}

// Titles repeating the artist lose that prefix, and every parenthetical comes off last, so "Pump (HDTracks)" also asks for "Pump"
func albumSearchVariants(q AlbumQuery) []string {
	variants := albumKindVariants(q.Album, q.Kind, q.Series)
	if q.Kind == "audiobook" {
		return variants
	}
	if artist, album := SplitArtistAlbum(q.Album); artist != "" && namesOverlap(artist, q.Artist) {
		variants = appendVariant(variants, album)
	}
	return appendVariant(variants, albumAnyParenRe.ReplaceAllString(q.Album, " "))
}

// Single names of a joined credit such as "Sia feat. Sean Paul" in written order, and nothing for a one-name credit
func albumArtistSpellings(credit string) []string {
	credit = strings.TrimSpace(credit)
	var names []string
	for _, name := range splitArtistCredits(trackFeatTailRe.ReplaceAllString(credit, "")) {
		name = collapseSpaces(albumAnyParenRe.ReplaceAllString(name, " "))
		if name == "" || strings.EqualFold(name, credit) {
			continue
		}
		names = appendVariant(names, name)
	}
	return names
}

func albumKindVariants(title, kind, series string) []string {
	if kind == "audiobook" {
		return AudiobookTitleVariants(title, series)
	}
	return AlbumTitleVariants(title)
}

func normalizedTitleForms(title, kind, series string) []string {
	var forms []string
	for _, v := range albumKindVariants(title, kind, series) {
		n := normalizeTitle(v)
		if n == "" {
			continue
		}
		duplicate := slices.Contains(forms, n)
		if !duplicate {
			forms = append(forms, n)
		}
	}
	return forms
}

// minScore is the title similarity the winner needs on top of the strictness cutoffs
func pickBestAlbumTitle(results []SearchResult, q AlbumQuery, strictness string, minScore float64, confirmed map[string]bool) (SearchResult, bool) {
	wantForms := normalizedTitleForms(q.Album, q.Kind, q.Series)
	if len(wantForms) == 0 {
		return results[0], true
	}
	// Catalog books without a series must match the episode title, not the series name in front of it
	episodeForms := wantForms
	series := strings.ReplaceAll(normalizeTitle(q.Series), " ", "")
	if q.Kind == "audiobook" && series != "" {
		episodeForms = nil
		for _, form := range wantForms {
			if rest := trimSeriesWords(form, series); rest != "" {
				episodeForms = append(episodeForms, rest)
			}
		}
	}
	words := episodeWords(trimSeriesWords(normalizeTitle(q.Album), series))
	titleScore := func(r SearchResult) float64 {
		forms := wantForms
		if strings.TrimSpace(r.Series) == "" {
			forms = episodeForms
		}
		best := 0.0
		for _, got := range normalizedTitleForms(r.Title, q.Kind, "") {
			for _, want := range forms {
				if s := albumTitleSimilarity(got, want); s > best {
					best = s
				}
			}
		}
		if best < 2 && confirmed[r.ID] && sharesMostWords(words, r.Title) {
			best = 2
		}
		return best
	}
	best, ok := pickBestScored(results, titleScore, q.Year, strictness, false)
	if ok && titleScore(best) < minScore {
		return best, false
	}
	return best, ok
}

// Secondary release group types that name a different record than the plain album, unless the query asks for one
var albumSideTypes = []string{"live", "remix", "compilation", "dj-mix", "mixtape/street", "demo"}

// Plain albums go before a single, an EP or a side record the query does not ask for, so scoring ties fall to the album
func preferPlainAlbums(results []SearchResult, q AlbumQuery) []SearchResult {
	wantTitle := normalizeTitle(q.Album)
	asked := func(t string) bool {
		if t == "compilation" && IsVariousArtists(q.Artist) {
			return true
		}
		return strings.Contains(wantTitle, strings.SplitN(t, "/", 2)[0])
	}
	plain := func(r SearchResult) bool {
		if len(r.ReleaseTypes) == 0 {
			return true
		}
		if r.ReleaseTypes[0] != "album" {
			return false
		}
		for _, t := range r.ReleaseTypes[1:] {
			for _, side := range albumSideTypes {
				if t == side && !asked(side) {
					return false
				}
			}
		}
		return true
	}
	var preferred, rest []SearchResult
	for _, r := range results {
		if plain(r) {
			preferred = append(preferred, r)
		} else {
			rest = append(rest, r)
		}
	}
	return append(preferred, rest...)
}

type MetadataFetcher struct {
	tmdb           *TMDBProvider
	tvdb           *TVDBProvider
	imdb           *IMDbProvider
	omdb           *OMDbProvider
	musicbrainz    *MusicBrainzProvider
	audiodb        *AudioDBProvider
	discogs        *DiscogsProvider
	audible        *AudibleProvider
	storytel       *StorytelProvider
	fanarttv       *FanartTVProvider
	settings       models.MetadataSettings
	forceRemote    bool
	StoredTitleIDs ProviderIDs
}

func NewMetadataFetcher(settings models.MetadataSettings) *MetadataFetcher {
	f := &MetadataFetcher{settings: settings}
	if settings.Providers.TMDBAPIKey != "" {
		f.tmdb = TMDBFor(settings)
	}
	if settings.Providers.TVDBAPIKey != "" {
		f.tvdb = NewTVDBProvider(settings.Providers.TVDBAPIKey, settings.Providers.TVDBPin, settings.ProviderLanguage)
	}
	if settings.RatingProvider == "imdb" {
		f.imdb = NewIMDbProvider()
	}
	if settings.Providers.OMDbAPIKey != "" {
		f.omdb = NewOMDbProvider(settings.Providers.OMDbAPIKey)
	}
	f.musicbrainz = NewMusicBrainzProvider()
	f.discogs = NewDiscogsProvider(settings.Providers.DiscogsToken)
	f.audiodb = NewAudioDBProvider(settings.Providers.AudioDBAPIKey, settings.ProviderLanguage)
	if settings.Providers.FanartTVAPIKey != "" {
		f.fanarttv = NewFanartTVProvider(settings.Providers.FanartTVAPIKey)
	}
	f.audible = NewAudibleProvider(settings.ProviderLanguage)
	f.storytel = NewStorytelProvider(settings.ProviderLanguage)
	return f
}

func (f *MetadataFetcher) ForceRemote() *MetadataFetcher {
	f.forceRemote = true
	return f
}

// Compare a sidecar with the stored identity first, then source tags on a first scan
func (d *TitleDetails) ReconcileSidecar(stored, tagged ProviderIDs) (ProviderIDs, bool) {
	if !stored.empty() {
		if d.IDs("").ConflictsWith(stored) {
			return stored, false
		}
		// Compatible local edits cannot introduce unverified ids on an existing match
		d.ID, d.TMDBID, d.TVDBID, d.IMDBID = "", "", "", nil
		return stored, true
	}
	if !tagged.empty() {
		return tagged, !d.IDs("").ConflictsWith(tagged)
	}
	return d.IDs(""), true
}

func (f *MetadataFetcher) providerKey(provider string, known ProviderIDs, series bool) string {
	switch provider {
	case "tmdb":
		stored := StoredIDs{IMDBID: known.IMDB}
		stored.TMDBID, _ = strconv.ParseInt(known.TMDB, 10, 64)
		stored.TVDBID, _ = strconv.ParseInt(known.TVDB, 10, 64)
		if stored == (StoredIDs{}) {
			return ""
		}
		id, _ := ResolveTMDBIDWith(f.tmdb, stored, series)
		return id
	case "tvdb":
		return known.TVDB
	case "omdb":
		return known.IMDB
	}
	return ""
}

// Provider requests of the copy run under ctx, so a cancelled scan stops waiting on throttles, while the receiver stays on Background
func (f *MetadataFetcher) WithContext(ctx context.Context) *MetadataFetcher {
	c := *f
	c.tmdb = scoped(f.tmdb, ctx)
	c.tvdb = scoped(f.tvdb, ctx)
	c.imdb = scoped(f.imdb, ctx)
	c.omdb = scoped(f.omdb, ctx)
	c.musicbrainz = scoped(f.musicbrainz, ctx)
	c.audiodb = scoped(f.audiodb, ctx)
	c.discogs = scoped(f.discogs, ctx)
	c.audible = scoped(f.audible, ctx)
	c.storytel = scoped(f.storytel, ctx)
	c.fanarttv = scoped(f.fanarttv, ctx)
	return &c
}

type chainStep[D any] struct {
	search  func(string, *int) ([]SearchResult, error)
	details func(string) (*D, error)
}

var (
	movieNativeProviders = map[string]bool{"tmdb": true, "omdb": true}
	movieSkipProviders   = map[string]bool{"tvdb": true, "audiodb": true, "musicbrainz": true, "discogs": true}
	tvNativeProviders    = map[string]bool{"tmdb": true, "tvdb": true}
	tvSkipProviders      = map[string]bool{"audiodb": true, "musicbrainz": true, "discogs": true}
)

// Query providers in priority order until the result is complete, rejecting conflicting identities
func runDetailsChain[D any, P interface {
	*D
	IDs(string) ProviderIDs
}](
	f *MetadataFetcher,
	searchTitle string,
	year *int,
	known ProviderIDs,
	rich func(*D) bool,
	fill func(acc, next *D) *D,
	native map[string]chainStep[D],
	nativeTokens, skipTokens map[string]bool,
	extMediaType string,
	extDetails func(ExternalProvider, string) (*D, error),
) (acc *D, accProvider string) {
	for _, provider := range f.settings.ProviderPriority {
		if rich(acc) {
			break
		}
		if provider == "local" || skipTokens[provider] {
			continue
		}
		var search func(string, *int) ([]SearchResult, error)
		var details func(string) (*D, error)
		if nativeTokens[provider] {
			step, ok := native[provider]
			if !ok {
				continue
			}
			search, details = step.search, step.details
		} else {
			ext, ok := ExternalProviderByID(provider)
			if !ok || !ext.SupportsMediaType(extMediaType) {
				continue
			}
			search = func(q string, y *int) ([]SearchResult, error) {
				return ext.Search(q, y, extMediaType)
			}
			details = func(id string) (*D, error) {
				return extDetails(ext, id)
			}
		}
		var d *D
		if key := f.providerKey(provider, known, extMediaType != "movie"); key != "" {
			var err error
			if d, err = details(key); err != nil || d == nil {
				continue
			}
		} else if f.forceRemote && !known.empty() {
			// Unresolved tags must not fall back to a name search
			continue
		}
		if d == nil {
			results, err := searchWithFallback(search, searchTitle, year)
			if err != nil || len(results) == 0 {
				continue
			}
			best, ok := pickBest(results, searchTitle, year, f.settings.MatchStrictness)
			if !ok {
				continue
			}
			if d, err = details(best.ID); err != nil || d == nil {
				continue
			}
		}
		if P(d).IDs(provider).ConflictsWith(known) {
			continue
		}
		if acc == nil {
			accProvider = provider
		}
		acc = fill(acc, d)
	}
	return acc, accProvider
}

const localDetailsProvider = "tmdb"

func (f *MetadataFetcher) FetchMovieMetadata(title string, year *int, videoFilePath string) (*MovieDetails, string, *LocalArtwork, error) {
	searchTitle, titleYear := ParseReleaseName(title)
	if year == nil {
		year = titleYear
	}

	var localDetails *MovieDetails
	var localArt *LocalArtwork
	if videoFilePath != "" && !f.forceRemote {
		mediaDir := filepath.Dir(videoFilePath)
		var err error
		if localDetails, localArt, err = LoadLocalMovieMetadata(mediaDir, videoFilePath); err != nil {
			log.Printf("metadata warning: NFO file of %s not readable: %v", videoFilePath, err)
		}
	}
	known := SourceIDs(videoFilePath, false)
	if localDetails != nil {
		var compatible bool
		known, compatible = localDetails.ReconcileSidecar(f.StoredTitleIDs, known)
		if !compatible {
			localDetails, localArt = nil, nil
		} else if localDetails.Locked {
			return localDetails, localDetailsProvider, localArt, nil
		}
	} else if !f.forceRemote && !f.StoredTitleIDs.empty() {
		known = f.StoredTitleIDs
	}

	native := map[string]chainStep[MovieDetails]{}
	if f.tmdb != nil {
		native["tmdb"] = chainStep[MovieDetails]{f.tmdb.SearchMovie, f.tmdb.GetMovieDetails}
	}
	if f.omdb != nil {
		native["omdb"] = chainStep[MovieDetails]{f.omdb.SearchMovie, f.omdb.GetMovieDetails}
	}
	acc, accProvider := runDetailsChain(f, searchTitle, year, known,
		isMovieDetailsRich, fillMovieDetails,
		native, movieNativeProviders, movieSkipProviders, "movie",
		func(ext ExternalProvider, id string) (*MovieDetails, error) { return ext.MovieDetails(id) })

	if acc != nil {
		f.OverlayRating(acc.IMDBID, &acc.Rating, &acc.RatingVotes)
		merged := mergeMovieDetails(acc, localDetails)
		if f.settings.PreferLocal {
			merged = mergeMovieDetails(localDetails, acc)
		}
		// The key is the provider's whichever side wins the fields, or a sidecar's TMDB id would be filed as the id of another provider
		merged.ID = acc.ID
		return merged, accProvider, localArt, nil
	}
	if localDetails != nil && localDetails.Title != "" {
		return localDetails, localDetailsProvider, localArt, nil
	}
	if localArt != nil && (localArt.PosterPath != "" || localArt.BackdropPath != "") {
		return &MovieDetails{Title: searchTitle}, localDetailsProvider, localArt, nil
	}
	return nil, "", nil, fmt.Errorf("no metadata found for movie: %s", title)
}

func (f *MetadataFetcher) FetchTVMetadata(title string, year *int, showDir string) (*TVDetails, string, *LocalArtwork, error) {
	searchTitle, titleYear := ParseReleaseName(title)
	if year == nil {
		year = titleYear
	}

	var localDetails *TVDetails
	var localArt *LocalArtwork
	if showDir != "" && !f.forceRemote {
		var err error
		if localDetails, localArt, err = LoadLocalTVMetadata(showDir); err != nil {
			log.Printf("metadata warning: NFO file in %s not readable: %v", showDir, err)
		}
	}
	known := SourceIDs(showDir, true)
	if localDetails != nil {
		var compatible bool
		known, compatible = localDetails.ReconcileSidecar(f.StoredTitleIDs, known)
		if !compatible {
			localDetails, localArt = nil, nil
		} else if localDetails.Locked {
			return localDetails, localDetailsProvider, localArt, nil
		}
	} else if !f.forceRemote && !f.StoredTitleIDs.empty() {
		known = f.StoredTitleIDs
	}

	native := map[string]chainStep[TVDetails]{}
	if f.tmdb != nil {
		native["tmdb"] = chainStep[TVDetails]{f.tmdb.SearchTV, f.tmdb.GetTVDetails}
	}
	if f.tvdb != nil {
		native["tvdb"] = chainStep[TVDetails]{f.tvdb.SearchTV, f.tvdb.GetTVDetails}
	}
	acc, accProvider := runDetailsChain(f, searchTitle, year, known,
		isTVDetailsRich, fillTVDetails,
		native, tvNativeProviders, tvSkipProviders, "tv_series",
		func(ext ExternalProvider, id string) (*TVDetails, error) { return ext.TVDetails(id) })

	if acc != nil {
		f.OverlayRating(acc.IMDBID, &acc.Rating, &acc.RatingVotes)
		merged := mergeTVDetails(acc, localDetails)
		if f.settings.PreferLocal {
			merged = mergeTVDetails(localDetails, acc)
		}
		merged.ID = acc.ID
		return merged, accProvider, localArt, nil
	}
	if localDetails != nil && localDetails.Title != "" {
		return localDetails, localDetailsProvider, localArt, nil
	}
	return nil, "", nil, fmt.Errorf("no metadata found for TV series: %s", title)
}

func (f *MetadataFetcher) OverlayRating(imdbID *string, ratingOut **float64, votesOut **int) {
	if f.settings.RatingProvider == "omdb" && imdbID != nil && f.omdb != nil {
		if rating, err := f.omdb.GetRating(*imdbID); err == nil {
			*ratingOut = &rating.Value
			if rating.Votes > 0 {
				votes := rating.Votes
				*votesOut = &votes
			}
		}
	}
	if f.settings.RatingProvider == "imdb" && imdbID != nil && f.imdb != nil {
		if rating, err := f.imdb.GetRating(*imdbID); err == nil {
			*ratingOut = &rating.Value
			if rating.Votes > 0 {
				votes := rating.Votes
				*votesOut = &votes
			}
		}
	}
}

func (f *MetadataFetcher) musicProviderOrder() []string {
	var order []string
	for _, p := range f.settings.ProviderPriority {
		if p == "audiodb" || p == "musicbrainz" || p == "discogs" {
			order = append(order, p)
		}
	}
	return order
}

func (f *MetadataFetcher) audiobookProviderOrder() []string {
	var order []string
	musicbrainz := false
	for _, p := range f.settings.ProviderPriority {
		switch p {
		case "audible", "storytel":
			order = append(order, p)
		case "musicbrainz":
			musicbrainz = true
		}
	}
	if musicbrainz {
		order = append(order, "musicbrainz")
	}
	return order
}

// The album providers that answer for an album kind, in the configured priority
func (f *MetadataFetcher) AlbumProviderOrder(kind string) []string {
	if kind == "audiobook" {
		return f.audiobookProviderOrder()
	}
	return f.musicProviderOrder()
}

// Album may already be a catalog title, so a stored identity that turns out wrong is searched again under LocalAlbum
type AlbumQuery struct {
	Artist       string
	Album        string
	LocalAlbum   string
	Year         *int
	Kind         string
	Series       string
	Number       int
	SeriesListed bool
}

// Audible and Storytel name the series of every book in one, so a book of theirs without a series stands alone
func catalogListsSeries(provider string) bool {
	return provider == "audible" || provider == "storytel"
}

// Podcast episodes and books without series and number cannot be a numbered episode, and the album keeps nothing of them
var ErrStoredIdentityWrong = errors.New("stored catalog identity does not belong to this album")

// Only hard facts count, so an identity picked by hand is never undone by a fuzzy title comparison
func bookContradicts(q AlbumQuery, provider string, d *AlbumDetails) bool {
	number := q.Number
	if number == 0 {
		number = AudiobookEpisodeNumber(q.LocalAlbum)
	}
	if number == 0 || q.Series == "" || !catalogListsSeries(provider) || strings.TrimSpace(d.Series) != "" {
		return false
	}
	return AlbumSequenceNumber(d.SeriesSequence) == 0 && AudiobookEpisodeNumber(d.Title) == 0 && !titleNamesSeries(d.Title, q.Series)
}

// Every run of letters or digits is one token, so "AC/DC" splits like its spaced spelling
func nameTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// Every token of the shorter name has to appear in the longer, so "Beatles" agrees with "The Beatles" and "Bach" not with "Bachman"
func namesOverlap(a, b string) bool {
	short, long := nameTokens(a), nameTokens(b)
	if len(short) == 0 || len(long) == 0 {
		return false
	}
	if strings.Join(short, "") == strings.Join(long, "") {
		return true
	}
	if len(short) > len(long) {
		short, long = long, short
	}
	have := make(map[string]bool, len(long))
	for _, token := range long {
		have[token] = true
	}
	for _, token := range short {
		if !have[token] {
			return false
		}
	}
	return true
}

// Compilation queries accept any credit, while a compilation credit on the provider side is no agreement
func artistsAgree(want, got string) bool {
	if IsVariousArtists(want) {
		return true
	}
	return namesOverlap(want, got)
}

// Needs a series word of four or more letters and a word of the title's own
func titleNamesSeries(title, series string) bool {
	seriesWords := map[string]bool{}
	for _, token := range nameTokens(series) {
		seriesWords[token] = true
	}
	named, own := false, false
	for _, token := range nameTokens(title) {
		switch {
		case !seriesWords[token]:
			own = true
		case len([]rune(token)) >= 4:
			named = true
		}
	}
	return named && own
}

// Words that say only that a title is an episode, not which one
var episodeLabelWords = map[string]bool{"folge": true, "episode": true, "kapitel": true, "teil": true}

// The words of four or more letters that tell one episode title from another
func episodeWords(title string) []string {
	var words []string
	for _, token := range nameTokens(title) {
		if len([]rune(token)) >= 4 && !episodeLabelWords[token] && strings.Trim(token, "0123456789") != "" {
			words = append(words, token)
		}
	}
	return words
}

// Reports whether a catalog title carries at least half of the given episode words
func sharesMostWords(words []string, title string) bool {
	if len(words) == 0 {
		return false
	}
	have := map[string]bool{}
	for _, token := range nameTokens(title) {
		have[token] = true
	}
	shared := 0
	for _, word := range words {
		if have[word] {
			shared++
		}
	}
	return shared*2 >= len(words)
}

// Drops leading words for as long as they spell the series, however the rip joined them
func trimSeriesWords(form, series string) string {
	words := strings.Fields(form)
	for {
		joined, cut := "", 0
		for i, word := range words {
			joined += word
			if joined == series {
				cut = i + 1
				break
			}
			if !strings.HasPrefix(series, joined) {
				break
			}
		}
		if cut == 0 {
			return strings.Join(words, " ")
		}
		words = words[cut:]
	}
}

func seriesAgree(want, got string) bool {
	w, g := BookSeriesKey(want), BookSeriesKey(got)
	if w == "" || g == "" {
		return false
	}
	return strings.Contains(g, w) || strings.Contains(w, g)
}

// Music titles buried in another are no match, since a listing holds "Live! Bootleg" for "Live", and audiobooks need a year unless lenient
func pickBestAlbum(results []SearchResult, q AlbumQuery, strictness string) (SearchResult, bool) {
	if len(results) == 0 {
		return SearchResult{}, false
	}
	minScore := 0.0
	if (q.Year == nil || q.Kind != "audiobook") && strictness != "lenient" {
		minScore = 2
	}
	candidates := results
	confirmed := map[string]bool{}
	if q.Kind == "audiobook" {
		wantNumber := q.Number
		if wantNumber == 0 {
			wantNumber = AudiobookEpisodeNumber(q.Album)
		}
		var kept []SearchResult
		for _, r := range candidates {
			// Collections file a series under their own folder name, so the album artist often carries the catalog's series
			if q.Series != "" && r.Series != "" && !seriesAgree(q.Series, r.Series) && (q.Artist == "" || !seriesAgree(q.Artist, r.Series)) {
				continue
			}
			if wantNumber > 0 {
				candNumber := 0
				if n, err := strconv.Atoi(strings.TrimSpace(r.SeriesSequence)); err == nil {
					candNumber = n
				}
				if candNumber == 0 {
					candNumber = AudiobookEpisodeNumber(r.Title)
				}
				if candNumber > 0 && candNumber != wantNumber {
					continue
				}
				confirmed[r.ID] = candNumber == wantNumber && strings.TrimSpace(r.Series) != ""
				// Numbered episodes are never a catalog book that has no series, no number and no series word
				if candNumber == 0 && q.SeriesListed && q.Series != "" && strings.TrimSpace(r.Series) == "" && !titleNamesSeries(r.Title, q.Series) {
					continue
				}
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			return SearchResult{}, false
		}
		candidates = kept
	}
	if q.Kind != "audiobook" && normalizeTitle(q.Artist) != "" {
		var agreeing, artistless, compilations []SearchResult
		for _, r := range candidates {
			switch {
			case normalizeTitle(r.Artist) == "":
				artistless = append(artistless, r)
			case artistsAgree(q.Artist, r.Artist):
				agreeing = append(agreeing, r)
			case IsVariousArtists(r.Artist):
				compilations = append(compilations, r)
			}
		}
		switch {
		case len(agreeing) > 0:
			candidates = agreeing
		case len(artistless) > 0:
			candidates = artistless
		case len(compilations) > 0:
			// Rips credited to one of the performers still find their compilation, but only under the exact title
			candidates = compilations
			minScore = 4
		default:
			return SearchResult{}, false
		}
	}
	return pickBestAlbumTitle(preferPlainAlbums(candidates, q), q, strictness, minScore, confirmed)
}

// Unknown tokens get MusicBrainz
func (f *MetadataFetcher) AlbumProvider(provider string) AlbumProvider {
	switch provider {
	case "audiodb":
		return f.audiodb
	case "discogs":
		return f.discogs
	case "audible":
		return f.audible
	case "storytel":
		return f.storytel
	default:
		return f.musicbrainz
	}
}

var artistDetailsMemo memo[*ArtistDetails]

// Nil for a compilation or an unknown artist. An error means the provider gave no answer, so nothing may be stored as unknown
func (f *MetadataFetcher) ArtistDetails(artist string) (*ArtistDetails, error) {
	if strings.TrimSpace(artist) == "" || IsVariousArtists(artist) {
		return nil, nil
	}
	key := normalizeTitle(artist)
	scope := f.settings.Providers.FanartTVAPIKey + "\x00" + f.settings.Providers.AudioDBAPIKey + "\x00" + f.settings.ProviderLanguage
	if cached, ok := artistDetailsMemo.get(scope, key); ok {
		return cached, nil
	}
	details, err := f.audiodb.ArtistDetails(artist, f.settings.ProviderLanguage)
	if err != nil {
		details = nil
	}
	if f.fanarttv != nil {
		if fanart := f.fanarttv.ArtistFanart(artist); fanart != nil {
			if details == nil {
				details = &ArtistDetails{Name: strings.TrimSpace(artist)}
			}
			details.Fanart = fanart
		}
	}
	if Unanswered(err) {
		return details, err
	}
	artistDetailsMemo.put(scope, key, details)
	return details, nil
}

// Adds the artist fanart as backdrop, never for an audiobook, whose backdrop comes from local art or its cover
func (f *MetadataFetcher) FillAlbumBackdrop(acc *AlbumDetails, q AlbumQuery) {
	if acc == nil || acc.BackdropURL != nil || q.Kind == "audiobook" {
		return
	}
	artist := acc.Artist
	if strings.TrimSpace(artist) == "" {
		artist = q.Artist
	}
	if details, _ := f.ArtistDetails(artist); details != nil {
		acc.BackdropURL = details.Fanart
	}
}

// When nothing matched and a provider was busy, the busy error is returned, since a later refresh may still find the album
func (f *MetadataFetcher) FetchAlbumMetadata(q AlbumQuery, storedIDs StoredAlbumIDs) (*AlbumDetails, string, error) {
	var lastErr, busyErr error
	noteErr := func(err error) {
		lastErr = err
		if errors.Is(err, ErrProviderBusy) {
			busyErr = err
		}
	}
	var acc *AlbumDetails
	accProvider := ""
	contradicted := false
	for _, provider := range AlbumProvidersForKind(q.Kind) {
		id := storedIDs[provider]
		if id == "" || acc != nil {
			continue
		}
		d, err := f.AlbumProvider(provider).GetAlbumDetails(id)
		switch {
		case errors.Is(err, ErrStoredIdentityWrong):
			contradicted = true
		case err != nil:
			noteErr(err)
		case q.Kind == "audiobook" && bookContradicts(q, provider, d):
			contradicted = true
		case q.Kind != "audiobook" && q.Artist != "" && d.Artist != "" && !artistsAgree(q.Artist, d.Artist):
			// Stored albums whose artist disagrees are searched past, not reset, since music has no folder facts to go back to
		default:
			acc = d
			accProvider = provider
		}
	}
	if acc != nil && isAlbumDetailsRich(acc, q.Kind) {
		f.FillAlbumBackdrop(acc, q)
		return acc, accProvider, nil
	}

	gapQ := q
	if contradicted && q.LocalAlbum != "" {
		gapQ.Album = q.LocalAlbum
	}
	if acc != nil {
		gapQ = AlbumQuery{Artist: acc.Artist, Album: acc.Title, Kind: q.Kind, Series: q.Series, Number: q.Number}
		if acc.ReleaseDate != nil {
			y := acc.ReleaseDate.Year()
			gapQ.Year = &y
		}
	}

	failedProviders := map[string]bool{}
	searchPass := func(artist, album string) {
		for _, provider := range f.AlbumProviderOrder(q.Kind) {
			if isAlbumDetailsRich(acc, q.Kind) {
				return
			}
			if failedProviders[provider] {
				continue
			}
			results, err := f.AlbumProvider(provider).SearchAlbum(artist, album, gapQ.Year)
			if err != nil {
				noteErr(err)
				failedProviders[provider] = true
				continue
			}
			strictness := f.settings.MatchStrictness
			if q.Kind == "audiobook" && provider == "musicbrainz" {
				strictness = "strict"
			}
			providerQ := gapQ
			providerQ.SeriesListed = catalogListsSeries(provider)
			best, ok := pickBestAlbum(results, providerQ, strictness)
			if !ok {
				continue
			}
			d, err := f.AlbumProvider(provider).GetAlbumDetails(best.ID)
			if err != nil {
				noteErr(err)
				continue
			}
			if acc == nil {
				accProvider = provider
			}
			acc = fillAlbumDetails(acc, d)
		}
	}

	variants := albumSearchVariants(gapQ)
	for i, variant := range variants {
		if i > 0 && acc != nil {
			break
		}
		searchPass(gapQ.Artist, variant)
	}
	if acc == nil && !IsVariousArtists(gapQ.Artist) {
		for _, name := range albumArtistSpellings(gapQ.Artist) {
			for _, variant := range variants {
				searchPass(name, variant)
				if acc != nil {
					break
				}
			}
			if acc != nil {
				break
			}
		}
	}
	if acc == nil && gapQ.Artist != "" {
		for _, variant := range variants {
			searchPass("", variant)
			if acc != nil {
				break
			}
		}
	}
	if acc != nil {
		f.FillAlbumBackdrop(acc, q)
		return acc, accProvider, nil
	}

	if contradicted {
		return nil, "", fmt.Errorf("no other match for %s: %w", gapQ.Album, ErrStoredIdentityWrong)
	}
	if busyErr != nil {
		return nil, "", busyErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no metadata found for album: %s", q.Album)
	}
	return nil, "", lastErr
}

func (f *MetadataFetcher) FetchEpisodeMetadata(seriesID string, seasonNumber, episodeNumber int) (*EpisodeDetails, error) {
	var lastErr error
	for _, provider := range f.settings.ProviderPriority {
		if provider != "tmdb" || f.tmdb == nil {
			continue
		}
		details, err := f.tmdb.GetTVEpisodeDetails(seriesID, seasonNumber, episodeNumber)
		if err == nil {
			return details, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no metadata found for episode")
}

const MaxImageBytes = 32 << 20

// How many bytes of a response http.DetectContentType needs to name it
const sniffBytes = 512

// Any other type is refused
var ImageExtensions = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
}

// The extensions artwork is looked for under, most likely first
var imageExtensionOrder = []string{".jpg", ".png", ".webp"}

// Stored under the extension the bytes call for. Returns the path written
func DownloadImage(ctx context.Context, url string, destPath string, maxBytes int64) (string, error) {
	if url == "" {
		return "", fmt.Errorf("empty URL")
	}
	if lower := strings.ToLower(url); !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("unsupported image URL scheme")
	}
	ctx = requestContext(ctx)
	path, err := downloadImage(ctx, url, destPath, maxBytes)
	switch {
	case retryableFailure(ctx, err):
		// The pooled connection is what usually died, so one more try goes out on a fresh one
		dropIdleConnections(providerHTTPClient)
		path, err = downloadImage(ctx, url, destPath, maxBytes)
	case hasHTTPStatus(err, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout):
		// Image hosts such as the archive.org nodes behind the Cover Art Archive fail for a moment now and then
		if sleepErr := sleepContext(ctx, imageRetryPause); sleepErr != nil {
			return "", sleepErr
		}
		path, err = downloadImage(ctx, url, destPath, maxBytes)
	}
	return path, err
}

// How long a download waits before it asks an image host that answered with a server error once more
var imageRetryPause = 2 * time.Second

func downloadImage(ctx context.Context, url string, destPath string, maxBytes int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return "", &transportError{err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The host of the request that answered, after redirects, is enough to tell one image source from another
		return "", &httpStatusError{Status: resp.StatusCode, URL: resp.Request.URL.Host}
	}

	if maxBytes <= 0 || resp.ContentLength > maxBytes {
		return "", fmt.Errorf("image exceeds %d bytes", maxBytes)
	}
	return SaveImage(transportReader{resp.Body}, url, destPath, maxBytes)
}

// Source only names the image in errors. The extension of destPath gives way to the one the bytes call for
func SaveImage(image io.Reader, source, destPath string, maxBytes int64) (string, error) {
	body := io.LimitReader(image, maxBytes+1)
	head := make([]byte, sniffBytes)
	read, err := io.ReadFull(body, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", fmt.Errorf("read image from %s failed: %w", source, err)
	}
	head = head[:read]
	ext, known := ImageExtensions[http.DetectContentType(head)]
	if !known {
		return "", fmt.Errorf("unsupported image format %q from %s", http.DetectContentType(head), source)
	}
	finalPath := ImagePathWithExt(destPath, ext)

	dir := filepath.Dir(finalPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("create image directory %s failed: %w (check metadata storage mode or write permissions)", dir, err)
	}
	file, err := atomicfile.Create(finalPath, 0o644)
	if err != nil {
		return "", fmt.Errorf("create image file %s failed: %w (check metadata storage mode or write permissions)", finalPath, err)
	}
	defer file.Abort()
	// The sniffed head was taken off the body, so it goes back in front of the rest
	size, err := io.Copy(file, io.MultiReader(bytes.NewReader(head), body))
	if err != nil {
		return "", fmt.Errorf("write image file %s failed: %w", finalPath, err)
	}
	if size > maxBytes {
		return "", fmt.Errorf("image exceeds %d bytes", maxBytes)
	}
	if err := file.Commit(); err != nil {
		return "", fmt.Errorf("save image file %s failed: %w", finalPath, err)
	}
	removeOtherImageExtensions(finalPath)
	return finalPath, nil
}

// Re-fetches that change format must not leave two files for one image
func removeOtherImageExtensions(keep string) {
	base := strings.TrimSuffix(keep, filepath.Ext(keep))
	for _, ext := range imageExtensionOrder {
		if candidate := base + ext; candidate != keep {
			_ = os.Remove(candidate)
		}
	}
}

// Keeps a sidecar's type segment such as the poster in name.poster.jpg
func ImagePathWithExt(path, ext string) string {
	return strings.TrimSuffix(path, filepath.Ext(path)) + ext
}

// True for the names GetImagePath gives, meaning an image Matinee downloaded rather than artwork that came with the files
func IsDownloadedImagePath(path, imageType string) bool {
	slashed := filepath.ToSlash(path)
	return strings.Contains(slashed, "."+imageType+".") || strings.Contains(slashed, "/images/"+imageType+"/")
}

// Default extension that DownloadImage replaces with the real one, so a reader wants FindImagePath
func GetImagePath(mediaPath string, imageType string, storeMode string, cachePath string) string {
	if storeMode == "cache" && cachePath != "" {
		key := sha256.Sum256([]byte(filepath.Clean(mediaPath)))
		return filepath.Join(cachePath, "images", imageType, fmt.Sprintf("%x.jpg", key))
	}
	base := filepath.Dir(mediaPath)
	name := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	return filepath.Join(base, name+"."+imageType+".jpg")
}

// Whatever format the image was saved in, or empty when there is none
func FindImagePath(mediaPath string, imageType string, storeMode string, cachePath string) string {
	base := GetImagePath(mediaPath, imageType, storeMode, cachePath)
	for _, ext := range imageExtensionOrder {
		if candidate := ImagePathWithExt(base, ext); fileExists(candidate) {
			return candidate
		}
	}
	return ""
}

func (f *MetadataFetcher) ShouldWriteNFO() bool {
	return f.settings.WriteNFO
}
