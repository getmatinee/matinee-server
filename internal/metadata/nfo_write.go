// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Writes NFO sidecars for movies, shows, seasons, episodes and albums from the shared document structs in nfo.go

package metadata

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/atomicfile"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/google/uuid"
)

type ArtworkPaths struct {
	PosterPath    string
	BackdropPath  string
	ClearPoster   bool
	ClearBackdrop bool
}

// Fill only adds, Edited writes the editor fields as they are, Identity overwrites everything the row knows
type NFOWriteMode int

const (
	FillNFO NFOWriteMode = iota
	EditedNFO
	IdentityNFO
)

type NFOAudioStream struct {
	Codec    string
	Language string
	Channels string
}

// The streams of one probed file. Without a video codec and without audio the file counts as not probed
type NFOStreams struct {
	VideoCodec      string
	Width           int
	Height          int
	DurationSeconds int
	Audio           []NFOAudioStream
	Subtitles       []string
}

func (s *NFOStreams) probed() bool {
	return s != nil && (s.VideoCodec != "" || len(s.Audio) > 0)
}

// NFO fields that live in the media table and its link tables outside the provider detail structs
type NFOMeta struct {
	DateAdded     time.Time
	Locked        bool
	Certification string
	Cast          []CastMember
	Keywords      []string
	SeasonNames   map[int]string
	Streams       *NFOStreams
	Mode          NFOWriteMode
}

// Streams are those of the first file of a movie, and a series has none of its own
func LoadNFOMeta(ctx context.Context, db *sql.DB, mediaID uuid.UUID) (NFOMeta, error) {
	var m NFOMeta
	var created sql.NullTime
	var cert sql.NullString
	var mediaType string
	if err := db.QueryRowContext(ctx, `
		SELECT created_at, metadata_locked, certification, media_type FROM media WHERE id = $1
	`, mediaID).Scan(&created, &m.Locked, &cert, &mediaType); err != nil {
		return m, err
	}
	if created.Valid {
		m.DateAdded = created.Time
	}
	m.Certification = cert.String

	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(p.tmdb_person_id, 0), p.name, mc.character, mc.cast_order, p.profile_path
		FROM media_cast mc
		JOIN people p ON p.id = mc.person_id
		WHERE mc.media_id = $1
		ORDER BY mc.cast_order, p.name
	`, mediaID)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	for rows.Next() {
		var member CastMember
		var profile string
		if err := rows.Scan(&member.TMDBID, &member.Name, &member.Character, &member.Order, &profile); err != nil {
			return m, err
		}
		if isWebAddress(profile) {
			member.ProfileURL = &profile
		}
		m.Cast = append(m.Cast, member)
	}
	if err := rows.Err(); err != nil {
		return m, err
	}

	if m.Keywords, err = mediaKeywordNames(ctx, db, mediaID); err != nil {
		return m, err
	}
	if mediatype.IsSeries(mediaType) {
		if m.SeasonNames, err = seasonNames(ctx, db, mediaID); err != nil {
			return m, err
		}
	} else {
		var fileID uuid.NullUUID
		err := db.QueryRowContext(ctx, `
			SELECT mf.id FROM media_files mf WHERE mf.media_id = $1 ORDER BY `+mediatype.PartOrderBy("mf")+` LIMIT 1
		`, mediaID).Scan(&fileID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
		if fileID.Valid {
			if m.Streams, err = loadFileStreams(ctx, db, fileID.UUID); err != nil {
				return m, err
			}
		}
	}
	return m, nil
}

// The seasons of a series that carry a name of their own, by number
func seasonNames(ctx context.Context, db *sql.DB, mediaID uuid.UUID) (map[int]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ts.season_number, ts.title
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		WHERE tv.media_id = $1 AND COALESCE(ts.title, '') <> ''`, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[int]string{}
	for rows.Next() {
		var number int
		var name string
		if err := rows.Scan(&number, &name); err != nil {
			return nil, err
		}
		if !genericSeasonTitle.MatchString(strings.TrimSpace(name)) {
			names[number] = strings.TrimSpace(name)
		}
	}
	return names, rows.Err()
}

func mediaKeywordNames(ctx context.Context, db *sql.DB, mediaID uuid.UUID) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT k.name FROM media_keywords mk JOIN keywords k ON k.id = mk.keyword_id
		WHERE mk.media_id = $1 ORDER BY k.name`, mediaID)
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

// Subtitle files beside the video are no streams of it, so only embedded tracks count
func loadFileStreams(ctx context.Context, db *sql.DB, fileID uuid.UUID) (*NFOStreams, error) {
	streams := &NFOStreams{}
	var videoCodec, audioCodec sql.NullString
	var width, height, duration sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT video_codec, audio_codec, width, height, duration_seconds FROM media_files WHERE id = $1
	`, fileID).Scan(&videoCodec, &audioCodec, &width, &height, &duration); err != nil {
		return nil, err
	}
	streams.VideoCodec = videoCodec.String
	streams.Width, streams.Height, streams.DurationSeconds = int(width.Int64), int(height.Int64), int(duration.Int64)

	audio, err := db.QueryContext(ctx, `
		SELECT COALESCE(codec, ''), COALESCE(language, ''), COALESCE(channels, '')
		FROM media_audio_tracks WHERE media_file_id = $1 ORDER BY track_index`, fileID)
	if err != nil {
		return nil, err
	}
	defer audio.Close()
	for audio.Next() {
		var track NFOAudioStream
		if err := audio.Scan(&track.Codec, &track.Language, &track.Channels); err != nil {
			return nil, err
		}
		streams.Audio = append(streams.Audio, track)
	}
	if err := audio.Err(); err != nil {
		return nil, err
	}
	if len(streams.Audio) == 0 && audioCodec.String != "" {
		streams.Audio = []NFOAudioStream{{Codec: audioCodec.String}}
	}

	subtitles, err := db.QueryContext(ctx, `
		SELECT COALESCE(language, '') FROM media_subtitle_tracks
		WHERE media_file_id = $1 AND COALESCE(source_path, '') = '' ORDER BY track_index`, fileID)
	if err != nil {
		return nil, err
	}
	defer subtitles.Close()
	for subtitles.Next() {
		var language string
		if err := subtitles.Scan(&language); err != nil {
			return nil, err
		}
		streams.Subtitles = append(streams.Subtitles, language)
	}
	return streams, subtitles.Err()
}

func lockDataValue(locked bool) string {
	if locked {
		return "true"
	}
	return "false"
}

func dateAddedValue(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(nfoDateAddedLayout)
}

func fieldSet(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

var stringListType = reflect.TypeOf([]string(nil))

// Text and lists of text that doc leaves empty come from prev. The exact fields are left as the row has them, empty included
func fillFromPrevious(doc, prev any, exact map[string]bool) {
	dv := reflect.ValueOf(doc).Elem()
	pv := reflect.ValueOf(prev).Elem()
	for i := 0; i < dv.NumField(); i++ {
		if exact[dv.Type().Field(i).Name] {
			continue
		}
		field, old := dv.Field(i), pv.Field(i)
		switch {
		case field.Kind() == reflect.String:
			if field.String() == "" {
				field.SetString(old.String())
			}
		case field.Type() == stringListType:
			if field.Len() == 0 {
				field.Set(old)
			}
		}
	}
}

// Several documents become several root elements in one file, which is how a file with more than one episode is described
func writeNFOFile(path, root string, payloads ...any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create NFO directory %s: %w", filepath.Dir(path), err)
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	for _, payload := range payloads {
		if err := enc.EncodeElement(payload, xml.StartElement{Name: xml.Name{Local: root}}); err != nil {
			return err
		}
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if tail := documentTail(payloads); tail != "" {
		buf.WriteString("\n" + tail + "\n")
	}
	if previous, err := os.ReadFile(path); err == nil && bytes.Equal(previous, buf.Bytes()) {
		return nil
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := atomicfile.WriteFile(path, buf.Bytes(), mode); err != nil {
		return fmt.Errorf("write NFO %s: %w", path, err)
	}
	return nil
}

// The text a combination file keeps behind its document, which is the link another tool identifies the title by
func documentTail(payloads []any) string {
	for _, payload := range payloads {
		value := reflect.Indirect(reflect.ValueOf(payload))
		if field := value.FieldByName("Tail"); field.IsValid() && field.String() != "" {
			return field.String()
		}
	}
	return ""
}

func relativeArtPath(baseDir, artPath string) string {
	if artPath == "" {
		return ""
	}
	if !filepath.IsAbs(artPath) {
		return artPath
	}
	if rel, err := filepath.Rel(baseDir, artPath); err == nil {
		return rel
	}
	return filepath.Base(artPath)
}

// Names the local image among the thumbs of the old file. Every other thumb stays where another tool put it
func withLocalThumb(prev []nfoThumb, path string, clear bool) []nfoThumb {
	thumbs := append([]nfoThumb(nil), prev...)
	i := localThumbIndex(thumbs)
	switch {
	case clear:
		if i >= 0 {
			thumbs = append(thumbs[:i], thumbs[i+1:]...)
		}
	case path == "":
	case i >= 0:
		thumbs[i].Value = path
	default:
		thumbs = append([]nfoThumb{{Value: path}}, thumbs...)
	}
	return thumbs
}

// Nil when neither a local path nor anything of another tool is left to write
func withLocalFanart(prev *nfoFanart, path string, clear bool) *nfoFanart {
	fanart := &nfoFanart{}
	if prev != nil {
		*fanart = *prev
	}
	fanart.Path = strings.TrimSpace(fanart.Path)
	switch {
	case clear:
		fanart.Path = ""
	case path != "":
		fanart.Path = path
	}
	if fanart.Path == "" && len(fanart.Extras) == 0 && len(fanart.Attrs) == 0 {
		return nil
	}
	return fanart
}

// The row only holds the first director, so a matching list in the file stays whole. With exact an empty row clears it
func keptDirectors(prev []nfoText, director string, exact bool) []nfoText {
	switch {
	case director == "" && exact:
		return nil
	case director == "" || (len(prev) > 0 && strings.EqualFold(strings.TrimSpace(prev[0].Value), director)):
		return prev
	}
	return []nfoText{{Value: director}}
}

func sameTrailer(a, b string) bool {
	if idA, idB := youtubeVideoID(a), youtubeVideoID(b); idA != "" || idB != "" {
		return idA == idB
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// The row holds one trailer, so a file that lists that one first keeps its whole list. exact drops the list of the file when the row has no trailer
func keptTrailers(prev []string, trailer string, exact bool) []string {
	switch {
	case trailer == "" && exact:
		return nil
	case trailer == "" || (len(prev) > 0 && sameTrailer(prev[0], trailer)):
		return prev
	}
	return []string{trailerElement(trailer)}
}

const ownRatingName = "default"

func sameRating(entry nfoRating, rating string) bool {
	block := nfoRatings{Ratings: []nfoRating{entry}}
	stated, _, ok := block.rating()
	row, err := strconv.ParseFloat(rating, 64)
	return ok && err == nil && stated-row < 0.05 && row-stated < 0.05
}

// Keeps the ratings of other providers. The rating of the row becomes the default
func mergedRatings(prev *nfoRatings, rating, votes string, mode NFOWriteMode) *nfoRatings {
	block := &nfoRatings{}
	if prev != nil && mode != IdentityNFO {
		*block = *prev
		block.Ratings = append([]nfoRating(nil), prev.Ratings...)
	}
	own := -1
	for i, entry := range block.Ratings {
		if strings.EqualFold(strings.TrimSpace(entry.Name), ownRatingName) {
			own = i
		}
	}
	switch i := block.defaultIndex(); {
	case rating == "" && mode == FillNFO:
	case rating == "":
		if own >= 0 {
			block.Ratings = append(block.Ratings[:own], block.Ratings[own+1:]...)
		}
	case i >= 0 && i != own && sameRating(block.Ratings[i], rating):
	default:
		if own < 0 {
			block.Ratings = append(block.Ratings, nfoRating{Name: ownRatingName})
			own = len(block.Ratings) - 1
		}
		block.Ratings[own].Value, block.Ratings[own].Max = rating, "10"
		if votes != "" {
			block.Ratings[own].Votes = votes
		}
		for j := range block.Ratings {
			block.Ratings[j].Default = ""
		}
		block.Ratings[own].Default = "true"
	}
	if len(block.Ratings) == 0 && len(block.Extras) == 0 && len(block.Attrs) == 0 {
		return nil
	}
	return block
}

// Under a new identity an id without a provider belongs to the old title and is dropped
func keptID(prev *nfoID, ids ProviderIDs, mode NFOWriteMode) *nfoID {
	if prev == nil {
		return nil
	}
	kept := nfoID{Value: strings.TrimSpace(prev.Value), Attrs: append([]xml.Attr(nil), prev.Attrs...)}
	row := map[string]string{"imdb": ids.IMDB, "tmdb": ids.TMDB, "tvdb": ids.TVDB}
	for i, a := range kept.Attrs {
		if id := row[strings.ToLower(a.Name.Local)]; id != "" {
			kept.Attrs[i].Value = id
		}
	}
	switch {
	case isIMDbID(kept.Value) && ids.IMDB != "":
		kept.Value = ids.IMDB
	case mode == IdentityNFO:
		kept.Value = ""
	}
	if kept.Value == "" && len(kept.Attrs) == 0 {
		return nil
	}
	return &kept
}

// Names of the row replace the entries of their seasons. Entries for other seasons stay, except under a new identity, whose seasons are other seasons
func mergedNamedSeasons(prev []nfoNamedSeason, names map[int]string, mode NFOWriteMode) []nfoNamedSeason {
	var seasons []nfoNamedSeason
	listed := map[int]bool{}
	if mode != IdentityNFO {
		for _, season := range prev {
			number, err := strconv.Atoi(strings.TrimSpace(season.Number))
			if name, ok := names[number]; err == nil && ok {
				season.Name = name
				listed[number] = true
			}
			seasons = append(seasons, season)
		}
	}
	var missing []int
	for number := range names {
		if !listed[number] {
			missing = append(missing, number)
		}
	}
	sort.Ints(missing)
	for _, number := range missing {
		seasons = append(seasons, nfoNamedSeason{Number: strconv.Itoa(number), Name: names[number]})
	}
	return seasons
}

// Kodi's credit of the old file stays while it names the album artist of the row, and follows the row when it does not
func keptKodiCredit(prev *albumNFO, row []string) ([]nfoArtistCredit, string) {
	var names []string
	for _, credit := range prev.ArtistCredits {
		names = append(names, credit.Artist)
	}
	credits, desc := prev.ArtistCredits, prev.ArtistDesc
	credit := func(names []string) string {
		return NormalizeAlbumArtist(strings.Join(trimmedValues(names), ", "))
	}
	if credit(names) == credit(row) || (len(names) == 0 && credit(strings.Split(desc, " / ")) == credit(row)) {
		return credits, desc
	}
	if len(credits) > 0 {
		credits = nil
		for _, name := range row {
			credits = append(credits, nfoArtistCredit{Artist: name})
		}
	}
	if desc != "" {
		desc = strings.Join(row, " / ")
	}
	return credits, desc
}

// Elements another tool keeps inside a track survive on the track of the same disc and position
func withTrackExtras(tracks, prev []albumNFOTrack) []albumNFOTrack {
	type slot struct{ disc, position string }
	old := make(map[slot][]nfoExtra, len(prev))
	for _, track := range prev {
		if len(track.Extras) > 0 {
			old[slot{strings.TrimSpace(track.Disc), strings.TrimSpace(track.Position)}] = track.Extras
		}
	}
	for i, track := range tracks {
		tracks[i].Extras = old[slot{track.Disc, track.Position}]
	}
	return tracks
}

// True when the names of the file make up the one credit the row holds
func sameCredit(names, row []string) bool {
	return len(row) == 1 && len(names) > 0 && NormalizeAlbumArtist(strings.Join(trimmedValues(names), ", ")) == NormalizeAlbumArtist(row[0])
}

// The row holds the artists as one credit, so a file whose separate names make up that credit keeps them apart
func keptArtists(prev, row []string) []string {
	if sameCredit(prev, row) {
		return prev
	}
	return row
}

// An outline that differs from the plot is a text of its own and stays. One that mirrors the plot follows it
func keptOutline(prev *titleNFO, outline string) string {
	if old := strings.TrimSpace(prev.Outline); old != "" && old != strings.TrimSpace(prev.Plot) {
		return prev.Outline
	}
	return outline
}

// An actor of the old file with the same name lends the portrait and the elements Matinee does not manage
func mergedActors(prev []nfoActor, cast []CastMember, mode NFOWriteMode) []nfoActor {
	if len(cast) == 0 {
		if mode == IdentityNFO {
			return nil
		}
		return prev
	}
	byName := make(map[string]nfoActor, len(prev))
	for _, old := range prev {
		byName[strings.ToLower(strings.TrimSpace(old.Name))] = old
	}
	actors := make([]nfoActor, 0, len(cast))
	for _, member := range cast {
		actor := nfoActor{Name: member.Name, Role: member.Character, Order: strconv.Itoa(member.Order)}
		if old, ok := byName[strings.ToLower(strings.TrimSpace(member.Name))]; ok {
			actor.Thumb, actor.TMDBID, actor.Extras = old.Thumb, old.TMDBID, old.Extras
			if old.SortOrder != "" {
				actor.SortOrder = actor.Order
			}
		}
		if member.TMDBID > 0 {
			actor.TMDBID = strconv.FormatInt(member.TMDBID, 10)
		}
		if member.ProfileURL != nil && isWebAddress(*member.ProfileURL) {
			actor.Thumb = *member.ProfileURL
		}
		actors = append(actors, actor)
	}
	return actors
}

// Tags only add up, since the file may hold tags of its owner next to the keywords of the row. A new identity starts over with the row's
func mergedTags(prev []nfoText, keywords []string, mode NFOWriteMode) []nfoText {
	var tags []nfoText
	if mode != IdentityNFO {
		tags = append(tags, prev...)
	}
	listed := make(map[string]bool, len(tags))
	for _, tag := range tags {
		listed[strings.ToLower(strings.TrimSpace(tag.Value))] = true
	}
	for _, keyword := range keywords {
		if key := strings.ToLower(strings.TrimSpace(keyword)); key != "" && !listed[key] {
			listed[key] = true
			tags = append(tags, nfoText{Value: keyword})
		}
	}
	return tags
}

// Kodi reads a channel count, while the probe stores the layout name where ffprobe has one. Empty for a layout that names no count
func channelCount(layout string) string {
	layout = strings.ToLower(strings.TrimSpace(layout))
	if n, err := strconv.Atoi(layout); err == nil {
		if n > 0 {
			return layout
		}
		return ""
	}
	switch layout {
	case "mono":
		return "1"
	case "stereo":
		return "2"
	}
	var full, low int
	if n, _ := fmt.Sscanf(layout, "%d.%d", &full, &low); n == 2 && full > 0 {
		return strconv.Itoa(full + low)
	}
	return ""
}

// Every decimal the rating has and at least one, so 7.421 is not rounded and 8 stays 8.0
func ratingValue(rating float64) string {
	value := strconv.FormatFloat(rating, 'f', -1, 64)
	if !strings.Contains(value, ".") {
		value += ".0"
	}
	return value
}

func positive(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// Without probe data the block of the old file stays whole. Elements of another tool inside a stream survive while the old file lists as many streams
func mergedFileInfo(prev *nfoFileInfo, streams *NFOStreams) *nfoFileInfo {
	if !streams.probed() {
		return prev
	}
	old := nfoFileInfo{}
	if prev != nil {
		old = *prev
	}
	info := &nfoFileInfo{Extras: old.Extras}
	details := &info.StreamDetails
	details.Extras = old.StreamDetails.Extras
	if streams.VideoCodec != "" {
		video := nfoVideoStream{Codec: streams.VideoCodec, Width: positive(streams.Width), Height: positive(streams.Height), Duration: positive(streams.DurationSeconds)}
		if len(old.StreamDetails.Video) == 1 {
			video.Extras = old.StreamDetails.Video[0].Extras
		}
		details.Video = []nfoVideoStream{video}
	}
	for i, track := range streams.Audio {
		audio := nfoAudioStream{Codec: track.Codec, Language: track.Language, Channels: channelCount(track.Channels)}
		if len(old.StreamDetails.Audio) == len(streams.Audio) {
			audio.Extras = old.StreamDetails.Audio[i].Extras
		}
		details.Audio = append(details.Audio, audio)
	}
	for i, language := range streams.Subtitles {
		subtitle := nfoSubtitleStream{Language: language}
		if len(old.StreamDetails.Subtitle) == len(streams.Subtitles) {
			subtitle.Extras = old.StreamDetails.Subtitle[i].Extras
		}
		details.Subtitle = append(details.Subtitle, subtitle)
	}
	return info
}

var (
	titleEditedFields   = fieldSet("Plot", "Outline", "Year", "Premiered", "Runtime", "Rating", "Genres")
	titleIdentityFields = fieldSet("Plot", "Outline", "Year", "Premiered", "Runtime", "Rating", "Genres",
		"OriginalTitle", "Tagline", "Status", "Studios", "Directors", "Trailers", "Votes", "MPAA")
	episodeEditedFields = fieldSet("Plot", "Aired", "Year")
	albumEditedFields   = fieldSet("Artists", "AlbumArtists", "Year", "ReleaseDate", "Premiered", "Review", "Genres", "BookSeries", "BookNumber", "Narrator")
)

func titleExactFields(mode NFOWriteMode) map[string]bool {
	switch mode {
	case EditedNFO:
		return titleEditedFields
	case IdentityNFO:
		return titleIdentityFields
	}
	return nil
}

// ids come attributed rather than from the polymorphic details ID, so a key from OMDb or a plugin is never written as tmdbid. root is movie or tvshow
func writeTitleNFO(nfoPath, root string, details *TitleDetails, runtime *int, ids ProviderIDs, art ArtworkPaths, meta NFOMeta) error {
	baseDir := filepath.Dir(nfoPath)
	doc := titleNFO{
		Title:     details.Title,
		Plot:      details.Overview,
		Outline:   details.Overview,
		Tagline:   details.Tagline,
		Genres:    details.Genres,
		Studios:   details.Studios,
		IMDBID:    ids.IMDB,
		TMDBID:    ids.TMDB,
		TVDBID:    ids.TVDB,
		MPAA:      meta.Certification,
		DateAdded: dateAddedValue(meta.DateAdded),
		LockData:  lockDataValue(meta.Locked),
	}
	director := ""
	if root == "tvshow" {
		doc.Status = details.Status
	} else {
		director = details.Director
		if runtime != nil {
			doc.Runtime = strconv.Itoa(*runtime)
		}
	}
	if details.ReleaseDate != nil {
		doc.Year = strconv.Itoa(details.ReleaseDate.Year())
		doc.Premiered = details.ReleaseDate.Format("2006-01-02")
	}
	if details.Rating != nil {
		doc.Rating = ratingValue(*details.Rating)
	}
	if details.RatingVotes != nil {
		doc.Votes = strconv.Itoa(*details.RatingVotes)
	}

	prev, _ := readNFO[titleNFO](nfoPath)
	if prev == nil {
		prev = &titleNFO{}
	}
	exact := titleExactFields(meta.Mode)
	fillFromPrevious(&doc, prev, exact)
	doc.Outline = keptOutline(prev, doc.Outline)
	doc.Directors = keptDirectors(prev.Directors, director, exact["Directors"])
	doc.Trailers = keptTrailers(prev.Trailers, details.Trailer, exact["Trailers"])
	doc.Ratings = mergedRatings(prev.Ratings, doc.Rating, doc.Votes, meta.Mode)
	doc.NamedSeasons = prev.NamedSeasons
	if root == "tvshow" {
		doc.NamedSeasons = mergedNamedSeasons(prev.NamedSeasons, meta.SeasonNames, meta.Mode)
	}
	doc.Actors = mergedActors(prev.Actors, meta.Cast, meta.Mode)
	doc.Tags = mergedTags(prev.Tags, meta.Keywords, meta.Mode)
	doc.Thumbs = withLocalThumb(prev.Thumbs, relativeArtPath(baseDir, art.PosterPath), art.ClearPoster)
	doc.Fanart = withLocalFanart(prev.Fanart, relativeArtPath(baseDir, art.BackdropPath), art.ClearBackdrop)
	doc.FileInfo = mergedFileInfo(prev.FileInfo, meta.Streams)
	if prev.DateAdded != "" {
		doc.DateAdded = prev.DateAdded
	}
	doc.Extras = prev.Extras
	doc.TMDBID = keptTMDBID(doc.TMDBID, ids)
	written := ProviderIDs{TMDB: doc.TMDBID, IMDB: doc.IMDBID, TVDB: doc.TVDBID}
	doc.UniqueIDs = mergedUniqueIDs(prev.UniqueIDs, written)
	doc.ID = keptID(prev.ID, written, meta.Mode)
	if doc.SeriesIMDBID != "" && doc.IMDBID != "" {
		doc.SeriesIMDBID = doc.IMDBID
	}
	return writeNFOFile(nfoPath, root, doc)
}

// Unknown providers and attributes stay. In a new list the first entry becomes the default
func mergedUniqueIDs(prev []nfoUniqueID, ids ProviderIDs) []nfoUniqueID {
	entries := append([]nfoUniqueID(nil), prev...)
	known := []struct{ provider, id string }{{"tmdb", ids.TMDB}, {"imdb", ids.IMDB}, {"tvdb", ids.TVDB}}
	for _, k := range known {
		id := strings.TrimSpace(k.id)
		if id == "" {
			continue
		}
		listed := false
		for i := range entries {
			if strings.EqualFold(strings.TrimSpace(entries[i].Type), k.provider) {
				entries[i].Value = id
				listed = true
			}
		}
		if listed {
			continue
		}
		entry := nfoUniqueID{Type: k.provider, Value: id}
		if len(entries) == 0 {
			entry.Default = "true"
		}
		entries = append(entries, entry)
	}
	return entries
}

// Only a tmdbid that is provably another provider's key is dropped, since a value this fetch did not learn must survive
func keptTMDBID(merged string, ids ProviderIDs) string {
	if merged != ids.TMDB && (merged == ids.TVDB || merged == ids.IMDB) {
		return ids.TMDB
	}
	return merged
}

// Writes the movie or show sidecar from the row, which is the record. mediaPath is the video of a movie and the folder of a series
func WriteTitleNFOFromDB(ctx context.Context, db *sql.DB, mediaID uuid.UUID, mediaPath string, art ArtworkPaths, mode NFOWriteMode) error {
	var mediaType string
	var title, overview, imdbID sql.NullString
	var tmdbID, tvdbID sql.NullInt32
	var releaseDate sql.NullTime
	var duration, ratingCount sql.NullInt32
	var rating sql.NullFloat64
	var tagline, status, studios, director, homepage, trailer sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT media_type, title, overview, imdb_id, tmdb_id, tvdb_id, release_date, duration_minutes, rating_average, rating_count,
		       tagline, production_status, studios, director, homepage, trailer_url
		FROM media WHERE id = $1
	`, mediaID).Scan(&mediaType, &title, &overview, &imdbID, &tmdbID, &tvdbID, &releaseDate, &duration, &rating, &ratingCount,
		&tagline, &status, &studios, &director, &homepage, &trailer); err != nil {
		return err
	}
	details := TitleDetails{Title: title.String, Overview: overview.String, TitleFacts: TitleFactsFromColumns(tagline, status, studios, director, homepage)}
	details.Trailer = strings.TrimSpace(trailer.String)
	var err error
	if details.Genres, err = MediaGenreNames(ctx, db, mediaID); err != nil {
		return err
	}
	if releaseDate.Valid {
		details.ReleaseDate = &releaseDate.Time
	}
	if rating.Valid {
		details.Rating = &rating.Float64
	}
	if ratingCount.Int32 > 0 {
		votes := int(ratingCount.Int32)
		details.RatingVotes = &votes
	}
	ids := ProviderIDs{IMDB: imdbID.String}
	if tmdbID.Valid {
		ids.TMDB = strconv.Itoa(int(tmdbID.Int32))
	}
	if tvdbID.Valid {
		ids.TVDB = strconv.Itoa(int(tvdbID.Int32))
	}
	meta, err := LoadNFOMeta(ctx, db, mediaID)
	if err != nil {
		return err
	}
	meta.Mode = mode

	if mediatype.IsSeries(mediaType) {
		nfoPath := FindTVShowNFO(mediaPath)
		if nfoPath == "" {
			nfoPath = filepath.Join(mediaPath, "tvshow.nfo")
		}
		return writeTitleNFO(nfoPath, "tvshow", &details, nil, ids, art, meta)
	}
	var runtime *int
	if duration.Valid {
		minutes := int(duration.Int32)
		runtime = &minutes
	}
	stem := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	nfoPath := FindMovieNFO(filepath.Dir(mediaPath), stem)
	if nfoPath == "" {
		nfoPath = filepath.Join(filepath.Dir(mediaPath), stem+".nfo")
	}
	return writeTitleNFO(nfoPath, "movie", &details, runtime, ids, art, meta)
}

type AlbumTrack struct {
	Disc            int
	Position        int
	Title           string
	DurationSeconds int
}

func WriteSeasonNFO(nfoPath string, data SeasonNFOData, art ArtworkPaths, meta NFOMeta) error {
	baseDir := filepath.Dir(nfoPath)
	doc := seasonNFO{
		Title:        data.Title,
		Plot:         data.Overview,
		Outline:      data.Overview,
		SeasonNumber: strconv.Itoa(data.SeasonNumber),
		DateAdded:    dateAddedValue(meta.DateAdded),
		LockData:     lockDataValue(meta.Locked),
	}
	if data.AirDate != nil {
		doc.Year = strconv.Itoa(data.AirDate.Year())
		doc.Premiered = data.AirDate.Format("2006-01-02")
		doc.ReleaseDate = data.AirDate.Format("2006-01-02")
	}
	prev, _ := readNFO[seasonNFO](nfoPath)
	if prev == nil {
		prev = &seasonNFO{}
	}
	fillFromPrevious(&doc, prev, nil)
	if prev.DateAdded != "" {
		doc.DateAdded = prev.DateAdded
	}
	doc.Extras = prev.Extras
	if prev.Art != nil {
		kept := *prev.Art
		doc.Art = &kept
	}
	if poster := relativeArtPath(baseDir, art.PosterPath); poster != "" {
		if doc.Art == nil {
			doc.Art = &nfoArt{}
		}
		doc.Art.Poster = poster
	}
	return writeNFOFile(nfoPath, "season", doc)
}

// Rows with neither title, overview nor air date leave an existing file untouched, so a hand-written sidecar survives
func WriteSeasonNFOFromDB(db *sql.DB, seriesMediaID uuid.UUID, seasonNumber int, seasonDir, posterPath string) error {
	var title, overview string
	var airDate, created sql.NullTime
	var locked bool
	if err := db.QueryRow(`
		SELECT COALESCE(ts.title, ''), COALESCE(ts.overview, ''), ts.air_date, ts.created_at, m.metadata_locked
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		JOIN media m ON tv.media_id = m.id
		WHERE m.id = $1 AND ts.season_number = $2
	`, seriesMediaID, seasonNumber).Scan(&title, &overview, &airDate, &created, &locked); err != nil {
		return err
	}
	nfoPath := filepath.Join(seasonDir, "season.nfo")
	if title == "" && overview == "" && !airDate.Valid {
		if _, err := os.Stat(nfoPath); err == nil {
			return nil
		}
	}
	data := SeasonNFOData{Title: title, Overview: overview, SeasonNumber: seasonNumber}
	if airDate.Valid {
		t := airDate.Time
		data.AirDate = &t
	}
	meta := NFOMeta{Locked: locked}
	if created.Valid {
		meta.DateAdded = created.Time
	}
	return WriteSeasonNFO(nfoPath, data, ArtworkPaths{PosterPath: posterPath}, meta)
}

// Id elements are exactly the ids given. Identity mode takes nothing but foreign elements from the old file, since its fields describe another album
func writeAlbumNFO(nfoPath string, details *AlbumDetails, ids StoredAlbumIDs, art ArtworkPaths, tracks []AlbumTrack, meta NFOMeta) error {
	if details == nil {
		return nil
	}
	baseDir := filepath.Dir(nfoPath)
	doc := albumNFO{
		Title:      details.Title,
		Review:     details.Overview,
		Genres:     details.Genres,
		BookSeries: details.Series,
		BookNumber: details.SeriesSequence,
		Narrator:   details.Narrator,
		DateAdded:  dateAddedValue(meta.DateAdded),
		LockData:   lockDataValue(meta.Locked),
	}
	if details.Artist != "" {
		doc.Artists = []string{details.Artist}
		doc.AlbumArtists = []string{details.Artist}
	}
	if details.ReleaseDate != nil {
		doc.Year = strconv.Itoa(details.ReleaseDate.Year())
		doc.ReleaseDate = details.ReleaseDate.Format("2006-01-02")
	}
	totalSeconds := 0
	for _, tr := range tracks {
		row := albumNFOTrack{Title: tr.Title}
		if tr.Disc > 0 {
			row.Disc = strconv.Itoa(tr.Disc)
		}
		if tr.Position > 0 {
			row.Position = strconv.Itoa(tr.Position)
		}
		if tr.DurationSeconds > 0 {
			row.Duration = fmt.Sprintf("%d:%02d", tr.DurationSeconds/60, tr.DurationSeconds%60)
			totalSeconds += tr.DurationSeconds
		}
		doc.Tracks = append(doc.Tracks, row)
	}
	if totalSeconds > 0 {
		doc.Runtime = strconv.Itoa(totalSeconds / 60)
	}

	prev, _ := readNFO[albumNFO](nfoPath)
	if prev == nil {
		prev = &albumNFO{}
	}
	posterPath, backdropPath := relativeArtPath(baseDir, art.PosterPath), relativeArtPath(baseDir, art.BackdropPath)
	if meta.Mode == IdentityNFO {
		doc.Thumbs = withLocalThumb(nil, posterPath, art.ClearPoster)
		doc.Fanart = withLocalFanart(nil, backdropPath, art.ClearBackdrop)
	} else {
		var exact map[string]bool
		if meta.Mode == EditedNFO {
			exact = albumEditedFields
		}
		fillFromPrevious(&doc, prev, exact)
		// While the album artist of the file stands, its artist list is the list of track artists another tool wrote
		if sameCredit(prev.AlbumArtists, doc.AlbumArtists) && len(prev.Artists) > 0 {
			doc.Artists = prev.Artists
		} else {
			doc.Artists = keptArtists(prev.Artists, doc.Artists)
		}
		doc.AlbumArtists = keptArtists(prev.AlbumArtists, doc.AlbumArtists)
		doc.ArtistCredits, doc.ArtistDesc = keptKodiCredit(prev, doc.AlbumArtists)
		// Jellyfin states the day twice, so its second element follows the first, and an empty row only clears it where the editor cleared the day
		if prev.Premiered != "" && (doc.ReleaseDate != "" || exact["ReleaseDate"]) {
			doc.Premiered = doc.ReleaseDate
		}
		if len(doc.Tracks) == 0 {
			doc.Tracks = prev.Tracks
		} else {
			doc.Tracks = withTrackExtras(doc.Tracks, prev.Tracks)
		}
		doc.Thumbs = withLocalThumb(prev.Thumbs, posterPath, art.ClearPoster)
		doc.Fanart = withLocalFanart(prev.Fanart, backdropPath, art.ClearBackdrop)
	}
	if prev.DateAdded != "" {
		doc.DateAdded = prev.DateAdded
	}
	doc.Extras, doc.Tail = prev.Extras, prev.Tail
	for provider, field := range doc.idFields() {
		*field = ids[provider]
	}
	return writeNFOFile(nfoPath, "album", doc)
}

func WriteAlbumNFOFromDB(ctx context.Context, db *sql.DB, mediaID uuid.UUID, mediaPath string, art ArtworkPaths, mode NFOWriteMode) error {
	var title, artist, overview, series, narrator string
	var releaseDate sql.NullTime
	var bookNumber sql.NullFloat64
	meta := NFOMeta{Mode: mode}
	var created sql.NullTime
	if err := db.QueryRow(`
		SELECT title, COALESCE(album_artist, ''), COALESCE(overview, ''), COALESCE(book_series, ''),
		       COALESCE(narrator, ''), book_number, release_date, created_at, metadata_locked
		FROM media WHERE id = $1
	`, mediaID).Scan(&title, &artist, &overview, &series, &narrator, &bookNumber, &releaseDate, &created, &meta.Locked); err != nil {
		return err
	}
	ids, err := LoadStoredAlbumIDs(db, mediaID)
	if err != nil {
		return err
	}
	if created.Valid {
		meta.DateAdded = created.Time
	}
	details := &AlbumDetails{Title: title, Artist: artist, Overview: overview, Series: series, Narrator: narrator}
	if bookNumber.Valid && bookNumber.Float64 > 0 {
		details.SeriesSequence = strconv.FormatFloat(bookNumber.Float64, 'f', -1, 64)
	}
	if releaseDate.Valid {
		t := releaseDate.Time
		details.ReleaseDate = &t
	}
	if details.Genres, err = MediaGenreNames(ctx, db, mediaID); err != nil {
		return err
	}
	var tracks []AlbumTrack
	trackRows, err := db.Query(`
		SELECT COALESCE(disc_number, 0), COALESCE(track_number, 0), COALESCE(title, ''), COALESCE(duration_seconds, 0)
		FROM media_files
		WHERE media_id = $1
		ORDER BY COALESCE(disc_number, 1), COALESCE(track_number, 0), file_path
	`, mediaID)
	if err != nil {
		return err
	}
	defer trackRows.Close()
	for trackRows.Next() {
		var tr AlbumTrack
		if err := trackRows.Scan(&tr.Disc, &tr.Position, &tr.Title, &tr.DurationSeconds); err != nil {
			return err
		}
		tracks = append(tracks, tr)
	}
	if err := trackRows.Err(); err != nil {
		return err
	}
	dir := AlbumDirForTrack(mediaPath)
	return writeAlbumNFO(filepath.Join(dir, "album.nfo"), details, ids, art, tracks, meta)
}

// One episode of a file as its sidecar describes it. StillPath empty keeps the still the old file names
type EpisodeSidecar struct {
	Details   EpisodeDetails
	StillPath string
	DateAdded time.Time
}

// Every document of an episode sidecar, nil for a file that holds none or has a broken one
func readEpisodeNFOs(nfoPath string) []episodeNFO {
	data, err := os.ReadFile(nfoPath)
	if err != nil {
		return nil
	}
	docs, err := decodeNFO[episodeNFO](data)
	if err != nil {
		return nil
	}
	return docs
}

func statesEpisode(doc episodeNFO, season, episode int) bool {
	if n, err := strconv.Atoi(strings.TrimSpace(doc.Episode)); err != nil || n != episode {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(doc.Season))
	return err != nil || n == season
}

// Pairs by episode number first, then in file order. Documents without an episode are dropped
func matchEpisodeDocs(prev []episodeNFO, episodes []EpisodeSidecar) []episodeNFO {
	matched := make([]episodeNFO, len(episodes))
	found := make([]bool, len(episodes))
	used := make([]bool, len(prev))
	for i, ep := range episodes {
		for j, doc := range prev {
			if !used[j] && statesEpisode(doc, ep.Details.SeasonNumber, ep.Details.EpisodeNumber) {
				matched[i], found[i], used[j] = doc, true, true
				break
			}
		}
	}
	next := 0
	for i := range episodes {
		if found[i] {
			continue
		}
		for next < len(prev) && used[next] {
			next++
		}
		if next < len(prev) {
			matched[i], used[next] = prev[next], true
		}
	}
	return matched
}

// One sidecar per file with one document per episode in it, in the order given
func WriteEpisodeNFO(nfoPath, showTitle string, episodes []EpisodeSidecar, meta NFOMeta) error {
	if len(episodes) == 0 {
		return nil
	}
	baseDir := filepath.Dir(nfoPath)
	previous := matchEpisodeDocs(readEpisodeNFOs(nfoPath), episodes)
	var exact map[string]bool
	if meta.Mode == EditedNFO {
		exact = episodeEditedFields
	}
	docs := make([]any, len(episodes))
	for i, ep := range episodes {
		details, prev := ep.Details, previous[i]
		doc := episodeNFO{
			Title:     details.Name,
			ShowTitle: showTitle,
			Plot:      details.Overview,
			Season:    strconv.Itoa(details.SeasonNumber),
			Episode:   strconv.Itoa(details.EpisodeNumber),
			DateAdded: dateAddedValue(ep.DateAdded),
			LockData:  lockDataValue(meta.Locked),
		}
		if details.AirDate != nil {
			doc.Aired = details.AirDate.Format("2006-01-02")
			doc.Year = strconv.Itoa(details.AirDate.Year())
		}
		if details.Runtime != nil {
			doc.Runtime = strconv.Itoa(*details.Runtime)
		}
		if details.Rating != nil {
			doc.Rating = ratingValue(*details.Rating)
		}
		fillFromPrevious(&doc, &prev, exact)
		// One document per episode is what Matinee writes, so the end number of a document that stood for several goes
		doc.EpisodeEnd = ""
		doc.Art = prev.Art
		if prev.Ratings != nil {
			doc.Ratings = mergedRatings(prev.Ratings, doc.Rating, "", meta.Mode)
		}
		doc.Thumbs = withLocalThumb(prev.Thumbs, relativeArtPath(baseDir, ep.StillPath), false)
		doc.FileInfo = mergedFileInfo(prev.FileInfo, meta.Streams)
		if prev.DateAdded != "" {
			doc.DateAdded = prev.DateAdded
		}
		doc.Extras = prev.Extras
		docs[i] = doc
	}
	return writeNFOFile(nfoPath, "episodedetails", docs...)
}

// The sidecar of the file that holds the episode, with every episode stored for that file. still and rating belong to episodeID alone
func WriteEpisodeNFOFromDB(ctx context.Context, db *sql.DB, episodeID uuid.UUID, episodePath, still string, rating *float64, mode NFOWriteMode) error {
	rows, err := db.QueryContext(ctx, `
		SELECT e.id, s.season_number, e.episode_number, COALESCE(e.title, ''), COALESCE(e.overview, ''),
		       e.air_date, e.duration_minutes, e.created_at, e.media_file_id, m.title, m.metadata_locked
		FROM tv_episodes e
		JOIN tv_seasons s ON e.season_id = s.id
		JOIN tv_series ser ON s.series_id = ser.id
		JOIN media m ON ser.media_id = m.id
		WHERE e.id = $1 OR e.media_file_id = (SELECT media_file_id FROM tv_episodes WHERE id = $1)
		ORDER BY s.season_number, e.episode_number
	`, episodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var episodes []EpisodeSidecar
	var showTitle string
	var fileID uuid.NullUUID
	meta := NFOMeta{Mode: mode}
	for rows.Next() {
		var id uuid.UUID
		var ep EpisodeSidecar
		var airDate, created sql.NullTime
		var runtime sql.NullInt32
		var file uuid.NullUUID
		if err := rows.Scan(&id, &ep.Details.SeasonNumber, &ep.Details.EpisodeNumber, &ep.Details.Name, &ep.Details.Overview,
			&airDate, &runtime, &created, &file, &showTitle, &meta.Locked); err != nil {
			return err
		}
		if airDate.Valid {
			ep.Details.AirDate = &airDate.Time
		}
		if runtime.Valid {
			minutes := int(runtime.Int32)
			ep.Details.Runtime = &minutes
		}
		if created.Valid {
			ep.DateAdded = created.Time
		}
		if id == episodeID {
			ep.StillPath, ep.Details.Rating, fileID = still, rating, file
		}
		episodes = append(episodes, ep)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if fileID.Valid {
		if meta.Streams, err = loadFileStreams(ctx, db, fileID.UUID); err != nil {
			return err
		}
	}
	nfoPath := strings.TrimSuffix(episodePath, filepath.Ext(episodePath)) + ".nfo"
	return WriteEpisodeNFO(nfoPath, showTitle, episodes, meta)
}
