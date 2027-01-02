// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// NFO sidecar documents for movies, shows, seasons, episodes and albums and their parsing into provider details, with writing in nfo_write.go

package metadata

import (
	"bytes"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"golang.org/x/text/encoding/charmap"
)

var errNoNFODocument = errors.New("no NFO document in the file")

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

var nfoDeclaredCharset = regexp.MustCompile(`(?i)^(\s*<\?xml[^>]*?)\s+encoding\s*=\s*["']([^"']*)["']`)

// ISO-8859-1 reads as Windows-1252, its superset, because files that claim the first are written in the second
var nfoCharmaps = map[string]*charmap.Charmap{
	"iso-8859-1":   charmap.Windows1252,
	"latin1":       charmap.Windows1252,
	"windows-1252": charmap.Windows1252,
	"cp1252":       charmap.Windows1252,
	"iso-8859-15":  charmap.ISO8859_15,
}

// Returns UTF-8 without a byte order mark. Anything else counts as Windows-1252, which older Windows tools wrote
func nfoUTF8(data []byte) []byte {
	data = bytes.TrimPrefix(data, utf8BOM)
	if len(data) >= 2 && ((data[0] == 0xFF && data[1] == 0xFE) || (data[0] == 0xFE && data[1] == 0xFF)) {
		data = utf16ToUTF8(data)
	}
	charset := ""
	if m := nfoDeclaredCharset.FindSubmatch(data); m != nil {
		charset = strings.ToLower(strings.TrimSpace(string(m[2])))
		data = append(append([]byte(nil), m[1]...), data[len(m[0]):]...)
	}
	table, declared := nfoCharmaps[charset]
	// Tools that write UTF-8 under an old declaration are common, while Windows-1252 text is next to never valid UTF-8
	if utf8.Valid(data) {
		return data
	}
	if !declared {
		table, declared = charmap.Windows1252, true
	}
	if declared {
		if decoded, err := table.NewDecoder().Bytes(data); err == nil {
			return decoded
		}
	}
	return data
}

func utf16ToUTF8(data []byte) []byte {
	little := data[0] == 0xFF
	units := make([]uint16, 0, len(data)/2)
	for i := 2; i+1 < len(data); i += 2 {
		if little {
			units = append(units, uint16(data[i])|uint16(data[i+1])<<8)
		} else {
			units = append(units, uint16(data[i])<<8|uint16(data[i+1]))
		}
	}
	return []byte(string(utf16.Decode(units)))
}

// Stops at a broken element. The text behind the last element becomes the Tail of the last document
func decodeNFO[T any](data []byte) ([]T, error) {
	text := nfoUTF8(data)
	dec := xml.NewDecoder(bytes.NewReader(text))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	var docs []T
	var failure error
	end := int64(0)
	for {
		var doc T
		if err := dec.Decode(&doc); err != nil {
			if !errors.Is(err, io.EOF) {
				failure = err
			}
			break
		}
		docs = append(docs, doc)
		end = dec.InputOffset()
	}
	if len(docs) == 0 {
		if failure == nil {
			failure = errNoNFODocument
		}
		return nil, failure
	}
	if tail := strings.TrimSpace(string(text[end:])); failure == nil && tail != "" {
		if field := reflect.ValueOf(&docs[len(docs)-1]).Elem().FieldByName("Tail"); field.IsValid() {
			field.SetString(tail)
		}
	}
	return docs, failure
}

const maxLinkTextBytes = 1 << 20

var (
	imdbLinkPattern = regexp.MustCompile(`(?i)imdb\.com/(?:[a-z]{2}/)?title/(tt\d{6,9})`)
	tmdbLinkPattern = regexp.MustCompile(`(?i)themoviedb\.org/(movie|tv)/(\d+)`)
	tvdbLinkPattern = regexp.MustCompile(`(?i)thetvdb\.com/[^\s"'<>]*[?&](?:id|seriesid)=(\d+)`)
)

// Links to two titles of one provider are a list and name nothing
func providerLinkIDs(text string, series bool) ProviderIDs {
	kind := "movie"
	if series {
		kind = "tv"
	}
	var tmdb [][]string
	for _, m := range tmdbLinkPattern.FindAllStringSubmatch(text, -1) {
		if strings.EqualFold(m[1], kind) {
			tmdb = append(tmdb, m)
		}
	}
	ids := ProviderIDs{
		IMDB: soleMatch(imdbLinkPattern.FindAllStringSubmatch(text, -1), 1),
		TMDB: soleMatch(tmdb, 2),
	}
	if series {
		ids.TVDB = soleMatch(tvdbLinkPattern.FindAllStringSubmatch(text, -1), 1)
	}
	return ids
}

func soleMatch(matches [][]string, group int) string {
	sole := ""
	for _, m := range matches {
		value := strings.ToLower(m[group])
		if sole != "" && sole != value {
			return ""
		}
		sole = value
	}
	return sole
}

// The ids a file names by link when it holds no document, empty for a file too large to be a text about one title
func linkOnlyIDs(path string, series bool) ProviderIDs {
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxLinkTextBytes {
		return ProviderIDs{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ProviderIDs{}
	}
	return providerLinkIDs(string(nfoUTF8(data)), series)
}

func (ids ProviderIDs) empty() bool {
	return ids.TMDB == "" && ids.TVDB == "" && ids.IMDB == ""
}

type nfoExtra struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Inner   string     `xml:",innerxml"`
}

// The text of the first element of that name among the elements Matinee does not manage
func extraText(extras []nfoExtra, name string) string {
	for _, extra := range extras {
		if strings.EqualFold(extra.XMLName.Local, name) {
			return strings.TrimSpace(html.UnescapeString(extra.Inner))
		}
	}
	return ""
}

type nfoUniqueID struct {
	Type    string     `xml:"type,attr"`
	Default string     `xml:"default,attr,omitempty"`
	Value   string     `xml:",chardata"`
	Attrs   []xml.Attr `xml:",any,attr"`
}

// Explicit provider tags win. Otherwise the first nonempty default ID wins, then the first nonempty ID of that provider
func nfoProviderID(explicit string, uniqueIDs []nfoUniqueID, provider string) string {
	if id := strings.TrimSpace(explicit); id != "" {
		return id
	}
	var first string
	for _, entry := range uniqueIDs {
		if !strings.EqualFold(strings.TrimSpace(entry.Type), provider) {
			continue
		}
		id := strings.TrimSpace(entry.Value)
		if id == "" {
			continue
		}
		if nfoBool(entry.Default) {
			return id
		}
		if first == "" {
			first = id
		}
	}
	return first
}

// Posters, banners and season art of other tools are further thumbs, told apart by their attributes
type nfoThumb struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Value string     `xml:",chardata"`
}

func (t nfoThumb) attr(name string) string {
	for _, a := range t.Attrs {
		if strings.EqualFold(a.Name.Local, name) {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func isWebAddress(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

// Index of the thumb that names the local poster or still, -1 without one. Addresses, season art and other aspects belong to the tool that wrote them
func localThumbIndex(thumbs []nfoThumb) int {
	for i, t := range thumbs {
		aspect := strings.ToLower(t.attr("aspect"))
		if aspect != "" && aspect != "poster" && aspect != "thumb" {
			continue
		}
		if t.attr("season") != "" || isWebAddress(t.Value) || strings.TrimSpace(t.Value) == "" {
			continue
		}
		return i
	}
	return -1
}

func localThumb(thumbs []nfoThumb) string {
	if i := localThumbIndex(thumbs); i >= 0 {
		return strings.TrimSpace(thumbs[i].Value)
	}
	return ""
}

// One name with the attributes another tool hangs on it, such as the tmdbid of a director
type nfoText struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Value string     `xml:",chardata"`
}

func nfoTextValues(elements []nfoText) []string {
	values := make([]string, len(elements))
	for i, element := range elements {
		values[i] = element.Value
	}
	return trimmedValues(values)
}

// Kodi nests one thumb per remote backdrop here, while Matinee writes the local path as text
type nfoFanart struct {
	Attrs  []xml.Attr `xml:",any,attr"`
	Path   string     `xml:",chardata"`
	Extras []nfoExtra `xml:",any"`
}

func (f *nfoFanart) localPath() string {
	if f == nil {
		return ""
	}
	return strings.TrimSpace(f.Path)
}

type nfoArt struct {
	Poster string     `xml:"poster,omitempty"`
	Extras []nfoExtra `xml:",any"`
}

// Kodi writes order and Jellyfin sortorder, and tmdbid is what keeps the person the same across a round trip
type nfoActor struct {
	Name      string     `xml:"name"`
	Role      string     `xml:"role,omitempty"`
	Order     string     `xml:"order,omitempty"`
	SortOrder string     `xml:"sortorder,omitempty"`
	Thumb     string     `xml:"thumb,omitempty"`
	TMDBID    string     `xml:"tmdbid,omitempty"`
	Extras    []nfoExtra `xml:",any"`
}

type nfoFileInfo struct {
	StreamDetails nfoStreamDetails `xml:"streamdetails"`
	Extras        []nfoExtra       `xml:",any"`
}

type nfoStreamDetails struct {
	Video    []nfoVideoStream    `xml:"video"`
	Audio    []nfoAudioStream    `xml:"audio"`
	Subtitle []nfoSubtitleStream `xml:"subtitle"`
	Extras   []nfoExtra          `xml:",any"`
}

type nfoVideoStream struct {
	Codec    string     `xml:"codec,omitempty"`
	Width    string     `xml:"width,omitempty"`
	Height   string     `xml:"height,omitempty"`
	Duration string     `xml:"durationinseconds,omitempty"`
	Extras   []nfoExtra `xml:",any"`
}

type nfoAudioStream struct {
	Codec    string     `xml:"codec,omitempty"`
	Language string     `xml:"language,omitempty"`
	Channels string     `xml:"channels,omitempty"`
	Extras   []nfoExtra `xml:",any"`
}

type nfoSubtitleStream struct {
	Language string     `xml:"language,omitempty"`
	Extras   []nfoExtra `xml:",any"`
}

// Kodi and Plex read ratings from this block only. Value is on the scale max names, ten when it names none
type nfoRating struct {
	Name    string     `xml:"name,attr,omitempty"`
	Max     string     `xml:"max,attr,omitempty"`
	Default string     `xml:"default,attr,omitempty"`
	Attrs   []xml.Attr `xml:",any,attr"`
	Value   string     `xml:"value"`
	Votes   string     `xml:"votes,omitempty"`
	Extras  []nfoExtra `xml:",any"`
}

type nfoRatings struct {
	Attrs   []xml.Attr  `xml:",any,attr"`
	Ratings []nfoRating `xml:"rating"`
	Extras  []nfoExtra  `xml:",any"`
}

// Index of the rating marked as the default, else of the first one, -1 for an empty block
func (r *nfoRatings) defaultIndex() int {
	if r == nil || len(r.Ratings) == 0 {
		return -1
	}
	for i, rating := range r.Ratings {
		if nfoBool(rating.Default) {
			return i
		}
	}
	return 0
}

// The default rating on the scale of ten with its votes, false when the block states none
func (r *nfoRatings) rating() (float64, *int, bool) {
	i := r.defaultIndex()
	if i < 0 {
		return 0, nil, false
	}
	entry := r.Ratings[i]
	value, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(entry.Value), ",", "."), 64)
	if err != nil || value <= 0 {
		return 0, nil, false
	}
	if scale, err := strconv.ParseFloat(strings.TrimSpace(entry.Max), 64); err == nil && scale >= 1 {
		value = value / scale * 10
	}
	if value > 10 {
		return 0, nil, false
	}
	var votes *int
	if n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(entry.Votes), ",", "")); err == nil && n > 0 {
		votes = &n
	}
	return value, votes, true
}

// Jellyfin and Emby name the provider of the id in an attribute and write an IMDb id as the text
type nfoID struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Value string     `xml:",chardata"`
}

// The id of that provider, from its attribute or from a text that only an IMDb id has the shape of
func (id *nfoID) provider(name string) string {
	if id == nil {
		return ""
	}
	for _, a := range id.Attrs {
		if strings.EqualFold(a.Name.Local, name) {
			return strings.TrimSpace(a.Value)
		}
	}
	if text := strings.TrimSpace(id.Value); name == "imdb" && isIMDbID(text) {
		return text
	}
	return ""
}

func isIMDbID(value string) bool {
	return len(value) > 2 && strings.HasPrefix(strings.ToLower(value), "tt") && strings.Trim(value[2:], "0123456789") == ""
}

type nfoNamedSeason struct {
	Number string     `xml:"number,attr"`
	Attrs  []xml.Attr `xml:",any,attr"`
	Name   string     `xml:",chardata"`
}

// One document for movie.nfo and tvshow.nfo. Runtime and director are written for a movie only, status and season names for a show only
type titleNFO struct {
	Title         string           `xml:"title"`
	OriginalTitle string           `xml:"originaltitle,omitempty"`
	Plot          string           `xml:"plot,omitempty"`
	Outline       string           `xml:"outline,omitempty"`
	Tagline       string           `xml:"tagline,omitempty"`
	Year          string           `xml:"year,omitempty"`
	Premiered     string           `xml:"premiered,omitempty"`
	Status        string           `xml:"status,omitempty"`
	Runtime       string           `xml:"runtime,omitempty"`
	Ratings       *nfoRatings      `xml:"ratings"`
	Rating        string           `xml:"rating,omitempty"`
	Votes         string           `xml:"votes,omitempty"`
	MPAA          string           `xml:"mpaa,omitempty"`
	ID            *nfoID           `xml:"id"`
	IMDBID        string           `xml:"imdbid,omitempty"`
	SeriesIMDBID  string           `xml:"imdb_id,omitempty"`
	TMDBID        string           `xml:"tmdbid,omitempty"`
	TVDBID        string           `xml:"tvdbid,omitempty"`
	UniqueIDs     []nfoUniqueID    `xml:"uniqueid,omitempty"`
	Genres        []string         `xml:"genre"`
	Tags          []nfoText        `xml:"tag"`
	Studios       []string         `xml:"studio"`
	Directors     []nfoText        `xml:"director"`
	Trailers      []string         `xml:"trailer"`
	NamedSeasons  []nfoNamedSeason `xml:"namedseason"`
	Actors        []nfoActor       `xml:"actor"`
	Thumbs        []nfoThumb       `xml:"thumb"`
	Fanart        *nfoFanart       `xml:"fanart"`
	FileInfo      *nfoFileInfo     `xml:"fileinfo"`
	DateAdded     string           `xml:"dateadded,omitempty"`
	LockData      string           `xml:"lockdata"`
	Extras        []nfoExtra       `xml:",any"`
	Tail          string           `xml:"-"`
}

type seasonNFO struct {
	Title        string     `xml:"title"`
	Plot         string     `xml:"plot,omitempty"`
	Outline      string     `xml:"outline,omitempty"`
	Year         string     `xml:"year,omitempty"`
	Art          *nfoArt    `xml:"art"`
	Premiered    string     `xml:"premiered,omitempty"`
	ReleaseDate  string     `xml:"releasedate,omitempty"`
	SeasonNumber string     `xml:"seasonnumber"`
	DateAdded    string     `xml:"dateadded,omitempty"`
	LockData     string     `xml:"lockdata"`
	Extras       []nfoExtra `xml:",any"`
	Tail         string     `xml:"-"`
}

// Jellyfin and Emby describe a file with several episodes as one document with an end number, while Matinee, Kodi and Plex use one document per episode
type episodeNFO struct {
	Title      string       `xml:"title"`
	ShowTitle  string       `xml:"showtitle,omitempty"`
	Plot       string       `xml:"plot,omitempty"`
	Season     string       `xml:"season"`
	Episode    string       `xml:"episode"`
	EpisodeEnd string       `xml:"episodenumberend,omitempty"`
	Aired      string       `xml:"aired,omitempty"`
	Year       string       `xml:"year,omitempty"`
	Runtime    string       `xml:"runtime,omitempty"`
	Ratings    *nfoRatings  `xml:"ratings"`
	Rating     string       `xml:"rating,omitempty"`
	Art        *nfoArt      `xml:"art"`
	Thumbs     []nfoThumb   `xml:"thumb"`
	FileInfo   *nfoFileInfo `xml:"fileinfo"`
	DateAdded  string       `xml:"dateadded,omitempty"`
	LockData   string       `xml:"lockdata"`
	Extras     []nfoExtra   `xml:",any"`
	Tail       string       `xml:"-"`
}

type albumNFOTrack struct {
	Disc     string     `xml:"disc,omitempty"`
	Position string     `xml:"position,omitempty"`
	Title    string     `xml:"title"`
	Duration string     `xml:"duration,omitempty"`
	Extras   []nfoExtra `xml:",any"`
}

// One artist of the album credit as Kodi writes it, with the MusicBrainz id it keeps beside the name
type nfoArtistCredit struct {
	Artist string     `xml:"artist"`
	Extras []nfoExtra `xml:",any"`
}

// Kodi writes albumArtistCredits and artistdesc, Jellyfin and Emby write albumartist, older Kodi files only artist
type albumNFO struct {
	Title         string            `xml:"title"`
	Artists       []string          `xml:"artist"`
	AlbumArtists  []string          `xml:"albumartist"`
	ArtistDesc    string            `xml:"artistdesc,omitempty"`
	ArtistCredits []nfoArtistCredit `xml:"albumArtistCredits"`
	Year          string            `xml:"year,omitempty"`
	ReleaseDate   string            `xml:"releasedate,omitempty"`
	Premiered     string            `xml:"premiered,omitempty"`
	Runtime       string            `xml:"runtime,omitempty"`
	Review        string            `xml:"review,omitempty"`
	Genres        []string          `xml:"genre"`
	BookSeries    string            `xml:"bookseries,omitempty"`
	BookNumber    string            `xml:"booknumber,omitempty"`
	Narrator      string            `xml:"narrator,omitempty"`
	MusicBrainzID string            `xml:"musicbrainzreleasegroupid,omitempty"`
	AudioDBID     string            `xml:"audiodbalbumid,omitempty"`
	DiscogsID     string            `xml:"discogsid,omitempty"`
	AudibleASIN   string            `xml:"audibleasin,omitempty"`
	StorytelID    string            `xml:"storytelid,omitempty"`
	Thumbs        []nfoThumb        `xml:"thumb"`
	Fanart        *nfoFanart        `xml:"fanart"`
	DateAdded     string            `xml:"dateadded,omitempty"`
	LockData      string            `xml:"lockdata"`
	Tracks        []albumNFOTrack   `xml:"track"`
	Extras        []nfoExtra        `xml:",any"`
	Tail          string            `xml:"-"`
}

// The album artist as the file credits it, by the element each tool uses for it. Jellyfin lists every track artist as artist, so that element comes last
func (doc *albumNFO) creditedArtists() []string {
	var credited []string
	for _, credit := range doc.ArtistCredits {
		credited = append(credited, credit.Artist)
	}
	for _, names := range [][]string{credited, {doc.ArtistDesc}, doc.AlbumArtists, doc.Artists} {
		var artists []string
		for _, name := range names {
			if name = strings.TrimSpace(html.UnescapeString(name)); name != "" {
				artists = append(artists, name)
			}
		}
		if len(artists) > 0 {
			return artists
		}
	}
	return nil
}

func nfoBool(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "true")
}

// Shared with the scanner for the disc suffix on an album name
const DiscWordPattern = `cd|disc|disk|dvd|vinyl|cassette|digital[\s._-]+media`

var discDirPattern = regexp.MustCompile(`(?i)^(?:` + DiscWordPattern + `)[\s._-]*([0-9]+)$`)

// Matches per-disc subfolders such as "CD1" or "Disc 2"
func MatchDiscDir(name string) (int, bool) {
	m := discDirPattern.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	disc, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return disc, true
}

// Climbs out of a per-disc subfolder, so "Album/CD1/track.flac" maps to "Album"
func AlbumDirForTrack(trackPath string) string {
	dir := filepath.Dir(trackPath)
	if _, ok := MatchDiscDir(filepath.Base(dir)); ok {
		return filepath.Dir(dir)
	}
	return dir
}

// Empty when absent
func FindAlbumNFO(albumDir string) string {
	p := filepath.Join(albumDir, "album.nfo")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

type AlbumNFOData struct {
	Details   AlbumDetails
	IDs       StoredAlbumIDs
	Locked    bool
	Artwork   LocalArtwork
	DateAdded *time.Time
}

// The album.nfo elements that hold provider ids, by provider token
func (doc *albumNFO) idFields() map[string]*string {
	return map[string]*string{
		"musicbrainz": &doc.MusicBrainzID, "audiodb": &doc.AudioDBID, "discogs": &doc.DiscogsID,
		"audible": &doc.AudibleASIN, "storytel": &doc.StorytelID,
	}
}

func ParseAlbumNFO(nfoPath string) (*AlbumNFOData, error) {
	raw, err := readNFO[albumNFO](nfoPath)
	if err != nil {
		return nil, err
	}
	out := &AlbumNFOData{IDs: StoredAlbumIDs{}, Locked: nfoBool(raw.LockData), DateAdded: parseDateAdded(raw.DateAdded), Artwork: LocalArtwork{
		PosterPath: localThumb(raw.Thumbs), BackdropPath: raw.Fanart.localPath(),
	}}
	for provider, field := range raw.idFields() {
		if id := strings.TrimSpace(*field); id != "" {
			out.IDs[provider] = id
		}
	}
	out.Details.Title = strings.TrimSpace(html.UnescapeString(raw.Title))
	out.Details.Artist = strings.Join(raw.creditedArtists(), ", ")
	out.Details.Overview = strings.TrimSpace(raw.Review)
	out.Details.Series = strings.TrimSpace(raw.BookSeries)
	out.Details.SeriesSequence = strings.TrimSpace(raw.BookNumber)
	out.Details.Narrator = strings.TrimSpace(html.UnescapeString(raw.Narrator))
	out.Details.Genres = SplitVocabularyList(raw.Genres)
	out.Details.ReleaseDate = statedDate([]string{raw.ReleaseDate, raw.Premiered}, raw.Year)
	return out, nil
}

// The first day the elements state, else the first of January of the year
func statedDate(days []string, year string) *time.Time {
	for _, day := range days {
		if t, err := time.Parse("2006-01-02", strings.TrimSpace(day)); err == nil {
			return &t
		}
	}
	if y, err := strconv.Atoi(strings.TrimSpace(year)); err == nil && y > 0 {
		t := time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
		return &t
	}
	return nil
}

type SeasonNFOData struct {
	Title        string
	Overview     string
	Poster       string
	AirDate      *time.Time
	DateAdded    *time.Time
	SeasonNumber int
	Locked       bool
}

func ParseSeasonNFO(nfoPath string) (*SeasonNFOData, error) {
	raw, err := readNFO[seasonNFO](nfoPath)
	if err != nil {
		return nil, err
	}
	out := &SeasonNFOData{
		Title:     strings.TrimSpace(raw.Title),
		Locked:    nfoBool(raw.LockData),
		DateAdded: parseDateAdded(raw.DateAdded),
		AirDate:   statedDate([]string{raw.Premiered, raw.ReleaseDate}, raw.Year),
	}
	if raw.Art != nil {
		out.Poster = strings.TrimSpace(raw.Art.Poster)
	}
	out.Overview = strings.TrimSpace(raw.Plot)
	if out.Overview == "" {
		out.Overview = strings.TrimSpace(raw.Outline)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(raw.SeasonNumber)); err == nil {
		out.SeasonNumber = n
	}
	return out, nil
}

// movie.nfo describes the one film of its folder, so in a folder with several films each has the sidecar named after its video
func FindMovieNFO(dir, videoBase string) string {
	if p := filepath.Join(dir, "movie.nfo"); fileExists(p) && folderHoldsOneFilm(dir, videoBase) {
		return p
	}
	if p := filepath.Join(dir, videoBase+".nfo"); fileExists(p) {
		return p
	}
	return ""
}

// Parts of the film, samples and extras are no further films
func folderHoldsOneFilm(dir, videoBase string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	own := filmStem(videoBase)
	for _, entry := range entries {
		if entry.IsDir() || !mediatype.ShouldIndex("movie", entry.Name()) {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if !strings.EqualFold(filmStem(stem), own) {
			return false
		}
	}
	return true
}

func filmStem(stem string) string {
	if base, _, ok := SplitPartSuffix(stem); ok {
		return base
	}
	return stem
}

func FindTVShowNFO(showDir string) string {
	p := filepath.Join(showDir, "tvshow.nfo")
	if fileExists(p) {
		return p
	}
	return ""
}

// The first document of the sidecar. The error tells an absent file from one that holds no document
func readNFO[T any](nfoPath string) (*T, error) {
	data, err := os.ReadFile(nfoPath)
	if err != nil {
		return nil, err
	}
	docs, err := decodeNFO[T](data)
	if len(docs) == 0 {
		return nil, err
	}
	return &docs[0], nil
}

func parseMovieNFO(nfoPath string) (*MovieDetails, error) {
	raw, err := readNFO[titleNFO](nfoPath)
	if err != nil {
		return nil, err
	}
	d := &MovieDetails{TitleDetails: titleNFOToDetails(raw, false)}
	if directors := nfoTextValues(raw.Directors); len(directors) > 0 {
		d.Director = directors[0]
	}
	d.Status = ""
	if m, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(raw.Runtime), " min")); err == nil {
		d.Runtime = &m
	}
	return d, nil
}

func ParseTVShowNFO(nfoPath string) (*TVDetails, error) {
	raw, err := readNFO[titleNFO](nfoPath)
	if err != nil {
		return nil, err
	}
	details := &TVDetails{TitleDetails: titleNFOToDetails(raw, true)}
	for _, season := range raw.NamedSeasons {
		number, err := strconv.Atoi(strings.TrimSpace(season.Number))
		if name := strings.TrimSpace(season.Name); err == nil && number >= 0 && name != "" {
			if details.SeasonNames == nil {
				details.SeasonNames = map[int]string{}
			}
			details.SeasonNames[number] = name
		}
	}
	return details, nil
}

// Nil when the file links to no single title
func linkOnlyDetails(nfoPath string, series bool) *TitleDetails {
	ids := linkOnlyIDs(nfoPath, series)
	if ids.empty() {
		return nil
	}
	details := &TitleDetails{TMDBID: ids.TMDB, TVDBID: ids.TVDB, ID: ids.TMDB}
	if ids.IMDB != "" {
		details.IMDBID = &ids.IMDB
	}
	return details
}

func LoadLocalMovieMetadata(mediaDir, videoFile string) (*MovieDetails, *LocalArtwork, error) {
	videoBase := strings.TrimSuffix(filepath.Base(videoFile), filepath.Ext(videoFile))
	nfoPath := FindMovieNFO(mediaDir, videoBase)
	if nfoPath == "" {
		return nil, DiscoverArtwork(mediaDir), nil
	}
	details, err := parseMovieNFO(nfoPath)
	if err != nil {
		if linked := linkOnlyDetails(nfoPath, false); linked != nil {
			return &MovieDetails{TitleDetails: *linked}, DiscoverArtwork(mediaDir), nil
		}
		return nil, DiscoverArtwork(mediaDir), err
	}
	art := DiscoverArtwork(mediaDir)
	promoteSidecarArtwork(mediaDir, art, details.PosterURL, details.BackdropURL)
	details.PosterURL = nil
	details.BackdropURL = nil
	return details, art, nil
}

func LoadLocalTVMetadata(showDir string) (*TVDetails, *LocalArtwork, error) {
	nfoPath := FindTVShowNFO(showDir)
	var details *TVDetails
	var err error
	if nfoPath != "" {
		details, err = ParseTVShowNFO(nfoPath)
		if err != nil {
			linked := linkOnlyDetails(nfoPath, true)
			if linked == nil {
				return nil, DiscoverArtwork(showDir), err
			}
			details = &TVDetails{TitleDetails: *linked}
		}
	}
	art := DiscoverArtwork(showDir)
	if details != nil {
		promoteSidecarArtwork(showDir, art, details.PosterURL, details.BackdropURL)
		details.PosterURL = nil
		details.BackdropURL = nil
	}
	return details, art, nil
}

// Used when nothing was found next to the media. Thumb and fanart hold paths, so the caller clears them before they reach the database
func promoteSidecarArtwork(baseDir string, art *LocalArtwork, poster, backdrop *string) {
	if art == nil {
		return
	}
	if art.PosterPath == "" && rawPathExists(baseDir, poster) {
		art.PosterPath = *poster
	}
	if art.BackdropPath == "" && rawPathExists(baseDir, backdrop) {
		art.BackdropPath = *backdrop
	}
}

const nfoDateAddedLayout = "2006-01-02 15:04:05"

// Jellyfin writes the layout above in UTC, and a time without a zone is read as UTC. Nil for a text that is no time and for a time that has not come yet
func parseDateAdded(value string) *time.Time {
	value = strings.TrimSpace(value)
	for _, layout := range []string{nfoDateAddedLayout, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		t, err := time.Parse(layout, value)
		if err != nil {
			continue
		}
		if t = t.UTC(); t.After(time.Now()) {
			return nil
		}
		return &t
	}
	return nil
}

// The time a sidecar of any kind says its title joined a library, nil for a file that says none
func SidecarDateAdded(nfoPath string) *time.Time {
	type dated struct {
		DateAdded string `xml:"dateadded"`
	}
	doc, err := readNFO[dated](nfoPath)
	if err != nil {
		return nil
	}
	return parseDateAdded(doc.DateAdded)
}

var youtubeTrailerPattern = regexp.MustCompile(`(?i)(?:youtube\.com/watch\?(?:[^\s#]*&)?v=|youtu\.be/|plugin\.video\.youtube/(?:play/)?\?(?:[^\s#]*&)?(?:video_id|videoid)=)([\w-]{6,})`)

func youtubeVideoID(link string) string {
	if m := youtubeTrailerPattern.FindStringSubmatch(link); m != nil {
		return m[1]
	}
	return ""
}

// Kodi and Jellyfin write trailers as a call of the YouTube add-on. Empty for anything that is no web address
func trailerWebAddress(value string) string {
	value = strings.TrimSpace(value)
	if id := youtubeVideoID(value); id != "" {
		return "https://www.youtube.com/watch?v=" + id
	}
	if isWebAddress(value) {
		return value
	}
	return ""
}

// The trailer element for a web address, in the add-on form Kodi and Jellyfin play for a YouTube video
func trailerElement(link string) string {
	if id := youtubeVideoID(link); id != "" {
		return "plugin://plugin.video.youtube/play/?video_id=" + id
	}
	return strings.TrimSpace(link)
}

// Tags of the provider win, then a uniqueid, then the id element and the tag Jellyfin writes for a show, then a link behind the document
func titleNFOIDs(raw *titleNFO, series bool) ProviderIDs {
	linked := providerLinkIDs(raw.Tail, series)
	first := func(values ...string) string {
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
		return ""
	}
	return ProviderIDs{
		IMDB: first(nfoProviderID(raw.IMDBID, raw.UniqueIDs, "imdb"), raw.SeriesIMDBID, raw.ID.provider("imdb"), linked.IMDB),
		TMDB: first(nfoProviderID(raw.TMDBID, raw.UniqueIDs, "tmdb"), raw.ID.provider("tmdb"), linked.TMDB),
		TVDB: first(nfoProviderID(raw.TVDBID, raw.UniqueIDs, "tvdb"), raw.ID.provider("tvdb"), linked.TVDB),
	}
}

func titleNFOToDetails(raw *titleNFO, series bool) TitleDetails {
	title := strings.TrimSpace(raw.Title)
	if title == "" {
		title = strings.TrimSpace(raw.OriginalTitle)
	}
	overview := strings.TrimSpace(raw.Plot)
	if overview == "" {
		overview = strings.TrimSpace(raw.Outline)
	}
	d := TitleDetails{
		Title:         title,
		Overview:      overview,
		Genres:        SplitVocabularyList(raw.Genres),
		Keywords:      nfoTextValues(raw.Tags),
		Certification: strings.TrimSpace(raw.MPAA),
		Cast:          nfoCast(raw.Actors),
		Locked:        nfoBool(raw.LockData),
	}
	d.Tagline = strings.TrimSpace(raw.Tagline)
	d.Status = strings.TrimSpace(raw.Status)
	d.Studios = trimmedValues(raw.Studios)
	d.ReleaseDate = statedDate([]string{raw.Premiered}, raw.Year)
	d.DateAdded = parseDateAdded(raw.DateAdded)
	for _, trailer := range raw.Trailers {
		if d.SidecarTrailer = trailerWebAddress(trailer); d.SidecarTrailer != "" {
			break
		}
	}
	// Kodi writes the block and reads the plain elements only where a file has no block
	if rating, votes, ok := raw.Ratings.rating(); ok {
		d.Rating, d.RatingVotes = &rating, votes
	} else {
		if f, err := strconv.ParseFloat(strings.TrimSpace(raw.Rating), 64); err == nil {
			d.Rating = &f
		}
		if v, err := strconv.Atoi(strings.TrimSpace(raw.Votes)); err == nil {
			d.RatingVotes = &v
		}
	}
	ids := titleNFOIDs(raw, series)
	if ids.IMDB != "" {
		d.IMDBID = &ids.IMDB
	}
	d.TMDBID, d.TVDBID = ids.TMDB, ids.TVDB
	d.ID = d.TMDBID
	if p := localThumb(raw.Thumbs); p != "" {
		d.PosterURL = &p
	}
	if p := raw.Fanart.localPath(); p != "" {
		d.BackdropURL = &p
	}
	return d
}

// Position in the file stands in where an actor states no order
func nfoCast(actors []nfoActor) []CastMember {
	var cast []CastMember
	for i, actor := range actors {
		name := strings.TrimSpace(html.UnescapeString(actor.Name))
		if name == "" {
			continue
		}
		member := CastMember{Name: name, Character: strings.TrimSpace(html.UnescapeString(actor.Role)), Order: i}
		for _, stated := range []string{actor.Order, actor.SortOrder} {
			if n, err := strconv.Atoi(strings.TrimSpace(stated)); err == nil && n >= 0 {
				member.Order = n
				break
			}
		}
		if id, err := strconv.ParseInt(strings.TrimSpace(actor.TMDBID), 10, 64); err == nil && id > 0 {
			member.TMDBID = id
		}
		if thumb := strings.TrimSpace(actor.Thumb); isWebAddress(thumb) {
			member.ProfileURL = &thumb
		}
		cast = append(cast, member)
	}
	return cast
}

// One audio or subtitle stream as an episode sidecar states it, for a file the probe cannot read
type NFOStreamTrack struct {
	Language string
	Codec    string
	Channels string
	Bitrate  string
	Default  string
	Forced   string
}

// One episode as its sidecar describes it. Numbers stay text, since a file may state none or something that is no number
type EpisodeNFOData struct {
	Title      string
	Plot       string
	Episode    string
	EpisodeEnd string
	Aired      string
	Runtime    string
	Poster     string
	Thumb      string
	DateAdded  *time.Time
	Audio      []NFOStreamTrack
	Subtitles  []NFOStreamTrack
}

// Every episode a sidecar describes. A broken element ends the list with what was read before it and comes with its error
func ReadEpisodeNFO(path string) ([]EpisodeNFOData, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	docs, err := decodeNFO[episodeNFO](data)
	episodes := make([]EpisodeNFOData, 0, len(docs))
	for _, doc := range docs {
		episode := EpisodeNFOData{
			Title:      doc.Title,
			Plot:       doc.Plot,
			Episode:    doc.Episode,
			EpisodeEnd: doc.EpisodeEnd,
			Aired:      doc.Aired,
			Runtime:    doc.Runtime,
			Thumb:      localThumb(doc.Thumbs),
			DateAdded:  parseDateAdded(doc.DateAdded),
		}
		if doc.Art != nil {
			episode.Poster = strings.TrimSpace(doc.Art.Poster)
		}
		if doc.FileInfo != nil {
			for _, audio := range doc.FileInfo.StreamDetails.Audio {
				episode.Audio = append(episode.Audio, NFOStreamTrack{
					Language: audio.Language, Codec: audio.Codec, Channels: audio.Channels,
					Bitrate: extraText(audio.Extras, "bitrate"), Default: extraText(audio.Extras, "default"), Forced: extraText(audio.Extras, "forced"),
				})
			}
			for _, subtitle := range doc.FileInfo.StreamDetails.Subtitle {
				episode.Subtitles = append(episode.Subtitles, NFOStreamTrack{
					Language: subtitle.Language, Codec: extraText(subtitle.Extras, "codec"),
					Default: extraText(subtitle.Extras, "default"), Forced: extraText(subtitle.Extras, "forced"),
				})
			}
		}
		episodes = append(episodes, episode)
	}
	return episodes, err
}

// Studio names may carry commas, so repeated elements are the only separator
func trimmedValues(values []string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func rawPathExists(base string, path *string) bool {
	if path == nil || strings.TrimSpace(*path) == "" {
		return false
	}
	p := *path
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	_, err := os.Stat(p)
	return err == nil
}
