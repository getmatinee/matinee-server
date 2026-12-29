// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Music album providers, meaning MusicBrainz with Cover Art Archive covers, and TheAudioDB

package metadata

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// One request per second is the anonymous limit, with headroom since exactly 1/s still triggers their 503 pushback
var musicBrainzThrottle requestThrottle

const musicBrainzInterval = 1100 * time.Millisecond

// Without a separator the whole query is the album and the artist stays empty
func SplitArtistAlbum(query string) (artist, album string) {
	for _, sep := range []string{" - ", " – ", " — ", ": "} {
		if before, after, ok := strings.Cut(query, sep); ok {
			return strings.TrimSpace(before), strings.TrimSpace(after)
		}
	}
	return "", strings.TrimSpace(query)
}

// All of them mean no single album artist, which matching and artist-image lookups must know
var variousArtistAliases = map[string]bool{
	"various artists":          true,
	"various":                  true,
	"va":                       true,
	"v a":                      true,
	"verschiedene":             true,
	"verschiedene interpreten": true,
	"verschiedenes":            true,
	"diverse interpreten":      true,
	"artisti vari":             true,
	"varios artistas":          true,
	"sampler":                  true,
	"compilation":              true,
}

// Known "Various Artists" spellings and long joined performer lists both count
func IsVariousArtists(name string) bool {
	if NormalizeAlbumArtist(name) == VariousArtists {
		return true
	}
	return variousArtistAliases[normalizeTitle(name)]
}

// Writing these into album_artist buries the real author forever, because later fills are only-if-empty
var placeholderAuthorNames = map[string]bool{
	"n n":       true,
	"nn":        true,
	"unbekannt": true,
	"unknown":   true,
	"anonymous": true,
	"anonym":    true,
	"diverse":   true,
	"various":   true,
}

func IsPlaceholderAuthor(name string) bool {
	return placeholderAuthorNames[normalizeTitle(name)]
}

// Tokens rips append to album folder names but catalogs leave out, stripped for retry spellings after the original title
var (
	albumVolumeRe       = regexp.MustCompile(`(?i)\b(?:vol(?:ume)?|pt|part)[.\s]*(\d+)`)
	albumLeadingZeroRe  = regexp.MustCompile(`\b0+([1-9]\d*)\b`)
	albumBracketRe      = regexp.MustCompile(`[\[{][^\]}]*[\]}]`)
	albumEditionParenRe = regexp.MustCompile(`(?i)\s*\([^)]*\b(?:deluxe|special|limited|remaster(?:ed)?|edition|bonus|anniversary|expanded|reissue|web|flac|promo|bootleg)\b[^)]*\)\s*$`)
	albumTrailingJunkRe = regexp.MustCompile(`(?i)[\s._-]+(?:cd\s*\d*|dis[ck]\s*\d+|web|flac|remastered|(?:special|deluxe|limited)(?:\s+edition)?)\s*$`)
	albumVAPrefixRe     = regexp.MustCompile(`(?i)^\s*va\s*-\s*`)
	albumAnyParenRe     = regexp.MustCompile(`\s*\([^)]*\)`)
)

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func appendVariant(variants []string, v string) []string {
	v = collapseSpaces(v)
	if v == "" {
		return variants
	}
	for _, existing := range variants {
		if strings.EqualFold(existing, v) {
			return variants
		}
	}
	return append(variants, v)
}

// Rips write "Vol. 04" or "Folge 04" while catalogues write "4", and a zero-padded query returns nothing
func withZeroTrimmedVariants(variants []string) []string {
	for _, v := range append([]string{}, variants...) {
		variants = appendVariant(variants, albumLeadingZeroRe.ReplaceAllString(v, "$1"))
	}
	return variants
}

// Original first, later entries only when they differ
func AlbumTitleVariants(title string) []string {
	title = strings.TrimSpace(title)
	variants := []string{title}
	variants = appendVariant(variants, albumVolumeRe.ReplaceAllString(title, "$1"))
	stripped := albumVAPrefixRe.ReplaceAllString(albumBracketRe.ReplaceAllString(title, " "), "")
	for {
		next := albumTrailingJunkRe.ReplaceAllString(albumEditionParenRe.ReplaceAllString(stripped, ""), "")
		if next == stripped {
			break
		}
		stripped = next
	}
	stripped = collapseSpaces(stripped)
	variants = appendVariant(variants, stripped)
	variants = appendVariant(variants, albumVolumeRe.ReplaceAllString(stripped, "$1"))
	return withZeroTrimmedVariants(variants)
}

// Rip episode prefixes like "001 - " or "015/" and catalogue "Folge NN:" labels must come off before titles compare
var (
	audiobookNumberPrefixRe = regexp.MustCompile(`^\s*(?:(\d{1,4})\s*[-./:]|(0\d{1,3})[\s_])\s*`)
	audiobookFolgePrefixRe  = regexp.MustCompile(`(?i)^\s*(?:folge|episode|kapitel)\s+(\d+)\s*[:.-]?\s*`)
	audiobookFolgeNumberRe  = regexp.MustCompile(`(?i)\b(?:folge|episode|kapitel)\s+(\d+)\b`)
)

// 0 means absent or unparseable, as with "1-3" box sets
func AlbumSequenceNumber(sequence string) float64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(sequence), 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// Leading numbering such as "003 - " or a "Folge NN" label anywhere, and 0 when none is found
func AudiobookEpisodeNumber(title string) int {
	for _, re := range []*regexp.Regexp{audiobookNumberPrefixRe, audiobookFolgeNumberRe} {
		m := re.FindStringSubmatch(title)
		for _, group := range m[min(1, len(m)):] {
			if n, err := strconv.Atoi(group); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// Original first, then numbering stripped, then series-prefixed since Hoerspiele catalogues match best on series plus title
func AudiobookTitleVariants(title, series string) []string {
	title = strings.TrimSpace(title)
	variants := []string{title}
	base := audiobookNumberPrefixRe.ReplaceAllString(title, "")
	base = audiobookFolgePrefixRe.ReplaceAllString(base, "")
	variants = appendVariant(variants, base)
	base = collapseSpaces(base)
	series = strings.TrimSpace(series)
	if base != "" && series != "" && !strings.Contains(strings.ToLower(base), strings.ToLower(series)) {
		variants = appendVariant(variants, series+" "+base)
	}
	return withZeroTrimmedVariants(variants)
}

var albumFolderYearRe = regexp.MustCompile(`^(.*\S)\s*\(((?:19|20)\d{2})\)$`)

// Strips one trailing " (YYYY)" suffix and returns the year when present
func ParseAlbumFolderName(name string) (string, *int) {
	m := albumFolderYearRe.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return strings.TrimSpace(name), nil
	}
	year, err := strconv.Atoi(m[2])
	if err != nil {
		return strings.TrimSpace(name), nil
	}
	return strings.TrimSpace(m[1]), &year
}

func luceneQuote(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

func musicBrainzAlbumQuery(artist, album string) string {
	var lucene []string
	if album != "" {
		lucene = append(lucene, "releasegroup:"+luceneQuote(album))
	}
	if artist != "" {
		lucene = append(lucene, "artist:"+luceneQuote(artist))
	}
	return strings.Join(lucene, " AND ")
}

type MusicBrainzProvider struct {
	providerContext
	client  *http.Client
	baseURL string
}

func NewMusicBrainzProvider() *MusicBrainzProvider {
	return &MusicBrainzProvider{
		client:  providerHTTPClient,
		baseURL: "https://musicbrainz.org/ws/2",
	}
}

// 503 and occasionally 429 signal rate-limit pushback, which the shared request helper absorbs with one delayed retry
func (p *MusicBrainzProvider) get(u string) ([]byte, error) {
	return musicBrainzThrottle.get(p.ctx, musicBrainzInterval, p.client, u, jsonHeaders())
}

// Cover Art Archive is a separate service outside the MusicBrainz rate limit
func (p *MusicBrainzProvider) coverArtGet(u string) ([]byte, error) {
	return httpGet(p.ctx, p.client, u, jsonHeaders())
}

type mbArtistCredit struct {
	Name       string `json:"name"`
	JoinPhrase string `json:"joinphrase"`
}

type mbTag struct {
	Count int    `json:"count"`
	Name  string `json:"name"`
}

type mbReleaseGroup struct {
	ID               string           `json:"id"`
	Title            string           `json:"title"`
	FirstReleaseDate string           `json:"first-release-date"`
	ArtistCredit     []mbArtistCredit `json:"artist-credit"`
	Genres           []mbTag          `json:"genres"`
	PrimaryType      string           `json:"primary-type"`
	SecondaryTypes   []string         `json:"secondary-types"`
}

func (rg mbReleaseGroup) releaseTypes() []string {
	var types []string
	for _, t := range append([]string{rg.PrimaryType}, rg.SecondaryTypes...) {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			types = append(types, t)
		}
	}
	return types
}

type mbSearchResponse struct {
	ReleaseGroups []mbReleaseGroup `json:"release-groups"`
}

func mbJoinArtistCredit(credits []mbArtistCredit) string {
	var b strings.Builder
	for _, c := range credits {
		b.WriteString(c.Name)
		if c.JoinPhrase != "" {
			b.WriteString(c.JoinPhrase)
		}
	}
	return strings.TrimSpace(b.String())
}

type caaImage struct {
	Image      string            `json:"image"`
	Front      bool              `json:"front"`
	Thumbnails map[string]string `json:"thumbnails"`
}

type caaResponse struct {
	Images []caaImage `json:"images"`
}

func caaHTTPS(u string) *string {
	if u == "" {
		return nil
	}
	if after, ok := strings.CutPrefix(u, "http://"); ok {
		u = "https://" + after
	}
	return &u
}

func pickCoverThumbnail(img caaImage) *string {
	for _, size := range []string{"500", "large", "small", "250", "1200"} {
		if v := img.Thumbnails[size]; v != "" {
			return caaHTTPS(v)
		}
	}
	return caaHTTPS(img.Image)
}

// Nil when the release group has no art or the archive is unavailable
func (p *MusicBrainzProvider) lookupCoverArt(releaseGroupID string) *string {
	if releaseGroupID == "" {
		return nil
	}
	u := fmt.Sprintf("https://coverartarchive.org/release-group/%s", url.PathEscape(releaseGroupID))
	resp, err := fetchJSON[caaResponse](p.coverArtGet, u)
	if err != nil {
		return nil
	}
	for _, img := range resp.Images {
		if img.Front {
			if v := pickCoverThumbnail(img); v != nil {
				return v
			}
		}
	}
	if len(resp.Images) > 0 {
		return pickCoverThumbnail(resp.Images[0])
	}
	return nil
}

func (p *MusicBrainzProvider) SearchAlbum(artist, album string, year *int) ([]SearchResult, error) {
	lucene := musicBrainzAlbumQuery(artist, album)
	if lucene == "" {
		return nil, nil
	}
	values := url.Values{}
	values.Set("query", lucene)
	values.Set("fmt", "json")
	values.Set("limit", "25")
	resp, err := fetchJSON[mbSearchResponse](p.get, p.baseURL+"/release-group?"+values.Encode())
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.ReleaseGroups))
	for _, rg := range resp.ReleaseGroups {
		// The archive's front-cover redirect is only a list preview, the applied cover goes through lookupCoverArt
		preview := fmt.Sprintf("https://coverartarchive.org/release-group/%s/front-500", url.PathEscape(rg.ID))
		results = append(results, SearchResult{
			ID:           rg.ID,
			Title:        rg.Title,
			Artist:       mbJoinArtistCredit(rg.ArtistCredit),
			ReleaseDate:  ParseReleaseDate(rg.FirstReleaseDate),
			PosterURL:    &preview,
			ReleaseTypes: rg.releaseTypes(),
		})
	}
	return results, nil
}

func (p *MusicBrainzProvider) GetAlbumDetails(releaseGroupID string) (*AlbumDetails, error) {
	values := url.Values{}
	values.Set("fmt", "json")
	values.Set("inc", "artists+genres")
	u := fmt.Sprintf("%s/release-group/%s?%s", p.baseURL, url.PathEscape(releaseGroupID), values.Encode())
	rg, err := fetchJSON[mbReleaseGroup](p.get, u)
	if err != nil {
		return nil, err
	}
	// Only curated genres count. The free-form tags of a release group name moods, places and "seen live" as often as genres
	genres := make([]string, 0, len(rg.Genres))
	for _, g := range rg.Genres {
		genres = append(genres, SplitVocabularyNames(g.Name)...)
	}
	return &AlbumDetails{
		ID:          rg.ID,
		Title:       rg.Title,
		Artist:      mbJoinArtistCredit(rg.ArtistCredit),
		ReleaseDate: ParseReleaseDate(rg.FirstReleaseDate),
		PosterURL:   p.lookupCoverArt(rg.ID),
		Genres:      genres,
	}, nil
}

// TheAudioDB grants the free key two requests per second
var audioDBThrottle requestThrottle

const audioDBInterval = 500 * time.Millisecond

// The artist listings TheAudioDB answered so far, scoped by API key and keyed by folded artist name
var audioDBDiscographyMemo memo[[]audioDBAlbum]

type AudioDBProvider struct {
	providerContext
	APIKey   string
	Language string
	client   *http.Client
	baseURL  string
}

func NewAudioDBProvider(apiKey, language string) *AudioDBProvider {
	return &AudioDBProvider{
		APIKey:   apiKey,
		Language: language,
		client:   providerHTTPClient,
		baseURL:  "https://www.theaudiodb.com/api/v1/json",
	}
}

type audioDBAlbum struct {
	IDAlbum          string `json:"idAlbum"`
	StrAlbum         string `json:"strAlbum"`
	StrArtist        string `json:"strArtist"`
	IntYearReleased  string `json:"intYearReleased"`
	StrGenre         string `json:"strGenre"`
	StrAlbumThumb    string `json:"strAlbumThumb"`
	StrDescriptionEN string `json:"strDescriptionEN"`
	StrDescriptionDE string `json:"strDescriptionDE"`
	StrDescriptionFR string `json:"strDescriptionFR"`
	StrDescriptionIT string `json:"strDescriptionIT"`
	StrDescriptionES string `json:"strDescriptionES"`
}

func (a audioDBAlbum) description(language string) string {
	text := audioDBText(map[string]string{"en": a.StrDescriptionEN, "de": a.StrDescriptionDE, "fr": a.StrDescriptionFR, "it": a.StrDescriptionIT, "es": a.StrDescriptionES}, language)
	return text
}

type audioDBAlbumResponse struct {
	Album []audioDBAlbum `json:"album"`
}

func (p *AudioDBProvider) key() string {
	if strings.TrimSpace(p.APIKey) == "" {
		// TheAudioDB's documented free/test key
		return "2"
	}
	return p.APIKey
}

func (p *AudioDBProvider) get(u string) ([]byte, error) {
	return audioDBThrottle.get(p.ctx, audioDBInterval, p.client, u, nil, p.key())
}

func audioDBThumb(thumb string) *string {
	if strings.TrimSpace(thumb) == "" {
		return nil
	}
	return &thumb
}

func (p *AudioDBProvider) toResult(a audioDBAlbum) SearchResult {
	return SearchResult{
		ID:          a.IDAlbum,
		Title:       a.StrAlbum,
		Artist:      a.StrArtist,
		Overview:    a.description(p.Language),
		ReleaseDate: ParseReleaseDate(a.IntYearReleased),
		PosterURL:   audioDBThumb(a.StrAlbumThumb),
	}
}

// TheAudioDB only searches by artist, and a title miss falls back to the artist's whole listing for the scorer
func (p *AudioDBProvider) SearchAlbum(artist, album string, year *int) ([]SearchResult, error) {
	if strings.TrimSpace(artist) == "" {
		return nil, nil
	}
	albums, err := p.searchAlbums(artist, album)
	if err != nil {
		return nil, err
	}
	if len(albums) == 0 && album != "" && !IsVariousArtists(artist) {
		if albums, err = p.discography(artist); err != nil {
			return nil, err
		}
	}
	results := make([]SearchResult, 0, len(albums))
	for _, a := range albums {
		results = append(results, p.toResult(a))
	}
	return results, nil
}

func (p *AudioDBProvider) searchAlbums(artist, album string) ([]audioDBAlbum, error) {
	values := url.Values{}
	values.Set("s", artist)
	if album != "" {
		values.Set("a", album)
	}
	u := fmt.Sprintf("%s/%s/searchalbum.php?%s", p.baseURL, url.PathEscape(p.key()), values.Encode())
	resp, err := fetchJSON[audioDBAlbumResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	return resp.Album, nil
}

// Every album TheAudioDB lists for an artist, asked once per process. An artist it does not know is remembered as empty
func (p *AudioDBProvider) discography(artist string) ([]audioDBAlbum, error) {
	key := normalizeTitle(artist)
	if albums, ok := audioDBDiscographyMemo.get(p.key(), key); ok {
		return albums, nil
	}
	albums, err := p.searchAlbums(artist, "")
	if err != nil {
		return nil, err
	}
	audioDBDiscographyMemo.put(p.key(), key, albums)
	return albums, nil
}

func (p *AudioDBProvider) GetAlbumDetails(albumID string) (*AlbumDetails, error) {
	u := fmt.Sprintf("%s/%s/album.php?m=%s", p.baseURL, url.PathEscape(p.key()), url.QueryEscape(albumID))
	resp, err := fetchJSON[audioDBAlbumResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	if len(resp.Album) == 0 {
		return nil, fmt.Errorf("TheAudioDB album %s not found", albumID)
	}
	a := resp.Album[0]
	return &AlbumDetails{
		ID:          a.IDAlbum,
		Title:       a.StrAlbum,
		Artist:      a.StrArtist,
		Overview:    a.description(p.Language),
		ReleaseDate: ParseReleaseDate(a.IntYearReleased),
		PosterURL:   audioDBThumb(a.StrAlbumThumb),
		Genres:      SplitVocabularyNames(a.StrGenre),
	}, nil
}

type audioDBArtist struct {
	IDArtist           string `json:"idArtist"`
	StrArtist          string `json:"strArtist"`
	StrMusicBrainzID   string `json:"strMusicBrainzID"`
	StrArtistFanart    string `json:"strArtistFanart"`
	StrArtistFanart2   string `json:"strArtistFanart2"`
	StrArtistFanart3   string `json:"strArtistFanart3"`
	StrArtistFanart4   string `json:"strArtistFanart4"`
	StrArtistWideThumb string `json:"strArtistWideThumb"`
	StrArtistThumb     string `json:"strArtistThumb"`
	StrCountry         string `json:"strCountry"`
	StrGenre           string `json:"strGenre"`
	StrWebsite         string `json:"strWebsite"`
	IntFormedYear      string `json:"intFormedYear"`
	IntBornYear        string `json:"intBornYear"`
	IntDiedYear        string `json:"intDiedYear"`
	StrBiographyEN     string `json:"strBiographyEN"`
	StrBiographyDE     string `json:"strBiographyDE"`
	StrBiographyFR     string `json:"strBiographyFR"`
	StrBiographyIT     string `json:"strBiographyIT"`
	StrBiographyES     string `json:"strBiographyES"`
}

type audioDBArtistResponse struct {
	Artists []audioDBArtist `json:"artists"`
}

// What TheAudioDB knows about an artist. Fanart is the first landscape image, with the wide thumb as the fallback
type ArtistDetails struct {
	Name          string
	AudioDBID     string
	MusicBrainzID string
	Biography     string
	Country       string
	FormedYear    int
	BornYear      int
	DiedYear      int
	Genre         string
	Website       string
	ThumbURL      *string
	Fanart        *string
}

// Nil without an error when TheAudioDB does not know them, and the biography falls back to English
func (p *AudioDBProvider) ArtistDetails(artist, language string) (*ArtistDetails, error) {
	values := url.Values{}
	values.Set("s", artist)
	u := fmt.Sprintf("%s/%s/search.php?%s", p.baseURL, url.PathEscape(p.key()), values.Encode())
	resp, err := fetchJSON[audioDBArtistResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	for _, a := range resp.Artists {
		if !artistsAgree(artist, a.StrArtist) {
			continue
		}
		details := &ArtistDetails{
			Name:          strings.TrimSpace(a.StrArtist),
			AudioDBID:     strings.TrimSpace(a.IDArtist),
			MusicBrainzID: strings.TrimSpace(a.StrMusicBrainzID),
			Country:       strings.TrimSpace(a.StrCountry),
			FormedYear:    audioDBYear(a.IntFormedYear),
			BornYear:      audioDBYear(a.IntBornYear),
			DiedYear:      audioDBYear(a.IntDiedYear),
			Genre:         strings.TrimSpace(a.StrGenre),
			Website:       audioDBWebsite(a.StrWebsite),
			ThumbURL:      audioDBThumb(a.StrArtistThumb),
		}
		details.Biography = audioDBText(map[string]string{"en": a.StrBiographyEN, "de": a.StrBiographyDE, "fr": a.StrBiographyFR, "it": a.StrBiographyIT, "es": a.StrBiographyES}, language)
		for _, img := range []string{a.StrArtistFanart, a.StrArtistFanart2, a.StrArtistFanart3, a.StrArtistFanart4, a.StrArtistWideThumb} {
			if v := strings.TrimSpace(img); v != "" {
				details.Fanart = &v
				break
			}
		}
		return details, nil
	}
	return nil, nil
}

func audioDBText(byLanguage map[string]string, language string) string {
	lang := strings.ToLower(strings.SplitN(strings.TrimSpace(language), "-", 2)[0])
	if text := strings.TrimSpace(byLanguage[lang]); text != "" {
		return text
	}
	return strings.TrimSpace(byLanguage["en"])
}

func audioDBYear(value string) int {
	year, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || year <= 0 {
		return 0
	}
	return year
}

// TheAudioDB writes websites without a scheme, and a bare host is not a link a browser can open
func audioDBWebsite(value string) string {
	site := strings.TrimSpace(value)
	if site == "" {
		return ""
	}
	if !strings.HasPrefix(site, "http://") && !strings.HasPrefix(site, "https://") {
		site = "https://" + site
	}
	return site
}
